package gitops

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/budget"
)

const (
	// SinceLastDiff compares the current working tree against the previous show_diff checkpoint.
	SinceLastDiff = "last_diff"
	// SinceProjectOpen compares the current working tree against the initial project-open snapshot.
	SinceProjectOpen = "project_open"
	// SinceGitHead compares the current working tree against HEAD (or the empty tree on unborn HEAD).
	SinceGitHead = "git_head"

	defaultDiffSessionID   = "gitops"
	maxDiffSessionIDBytes  = 128
	maxDiffChatCursors     = 1024
	defaultSpillPreviewTok = 2000

	syntheticAuthorName  = "webjjonku"
	syntheticAuthorEmail = "webjjonku@local"
	syntheticAuthorDate  = "1700000000 +0000"
)

// ShowDiffRequest configures an incremental or baseline diff query.
type ShowDiffRequest struct {
	Since        string
	Advance      *bool
	IncludePatch *bool
	Path         string
	SessionID    string
	MaxTokens    int
}

// ShowDiffResult holds the structured and rendered output of ShowDiff.
type ShowDiffResult struct {
	Since      string                `json:"since"`
	BaseOID    string                `json:"baseOid"`
	CurrentOID string                `json:"currentOid"`
	Stat       string                `json:"stat"`
	Patch      string                `json:"patch,omitempty"`
	Text       string                `json:"text"`
	HasChanges bool                  `json:"hasChanges"`
	Advanced   bool                  `json:"advanced"`
	Spilled    bool                  `json:"spilled"`
	Artifact   *artifact.ArtifactRef `json:"artifact,omitempty"`
}

type chatDiffCursor struct {
	sessionID string
	oid       string
	elem      *list.Element
}

type repoCheckpointState struct {
	opMu           sync.Mutex // serializes snapshot/diff operations and guards fields below
	closed         bool
	repoDir        string
	realObjDir     string
	tempObjDir     string
	projectOpenOID string
	lastDiffByChat map[string]*chatDiffCursor
	lastDiffOrder  *list.List // front = MRU, back = LRU; Value = *chatDiffCursor
}

func (st *repoCheckpointState) getLastDiffOIDLocked(sessionID string) string {
	if st.lastDiffByChat == nil {
		return ""
	}
	cur, ok := st.lastDiffByChat[sessionID]
	if !ok {
		return ""
	}
	if cur.elem != nil && st.lastDiffOrder != nil {
		st.lastDiffOrder.MoveToFront(cur.elem)
	}
	return cur.oid
}

func (st *repoCheckpointState) setLastDiffOIDLocked(sessionID, oid string) {
	if st.lastDiffByChat == nil {
		st.lastDiffByChat = make(map[string]*chatDiffCursor)
	}
	if st.lastDiffOrder == nil {
		st.lastDiffOrder = list.New()
	}
	if cur, ok := st.lastDiffByChat[sessionID]; ok {
		cur.oid = oid
		if cur.elem != nil {
			st.lastDiffOrder.MoveToFront(cur.elem)
		}
		return
	}
	cur := &chatDiffCursor{sessionID: sessionID, oid: oid}
	cur.elem = st.lastDiffOrder.PushFront(cur)
	st.lastDiffByChat[sessionID] = cur
	for len(st.lastDiffByChat) > maxDiffChatCursors {
		back := st.lastDiffOrder.Back()
		if back == nil {
			break
		}
		old := back.Value.(*chatDiffCursor)
		st.lastDiffOrder.Remove(back)
		delete(st.lastDiffByChat, old.sessionID)
	}
}

// CheckpointManager maintains per-repository synthetic diff checkpoints using
// isolated temporary indexes and temporary object directories so the user's real
// .git/index and .git/objects are never mutated.
type CheckpointManager struct {
	artifacts *artifact.Store

	mu     sync.RWMutex // guards repos and closed
	closed bool
	repos  map[string]*repoCheckpointState
}

// NewCheckpointManager creates a thread-safe CheckpointManager. If artifacts is
// non-nil, oversized unified patches (> 16 KiB or > 200 lines) are spilled to
// artifact://N losslessly.
func NewCheckpointManager(artifacts *artifact.Store) *CheckpointManager {
	return &CheckpointManager{
		artifacts: artifacts,
		repos:     make(map[string]*repoCheckpointState),
	}
}

// Close removes all temporary Git object directories created by the manager.
// Close is safe to call multiple times.
func (m *CheckpointManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	repos := m.repos
	m.repos = nil
	m.mu.Unlock()

	var errs []error
	for _, st := range repos {
		st.opMu.Lock()
		st.closed = true
		if st.tempObjDir != "" {
			if err := os.RemoveAll(st.tempObjDir); err != nil {
				errs = append(errs, fmt.Errorf("remove temp git objects %q: %w", st.tempObjDir, err))
			}
			st.tempObjDir = ""
		}
		st.opMu.Unlock()
	}
	return errors.Join(errs...)
}

// EnsureProjectOpen records the initial synthetic snapshot for repoDir if one
// has not yet been recorded. Subsequent calls for the same repo are no-ops.
func (m *CheckpointManager) EnsureProjectOpen(ctx context.Context, repoDir string) error {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return err
	}
	st, err := m.getOrCreateState(dir)
	if err != nil {
		return err
	}

	st.opMu.Lock()
	defer st.opMu.Unlock()
	if st.closed {
		return ErrManagerClosed
	}
	if st.projectOpenOID != "" {
		return nil
	}

	oid, err := m.createSnapshotLocked(ctx, st)
	if err != nil {
		return err
	}
	st.projectOpenOID = oid
	if st.getLastDiffOIDLocked(defaultDiffSessionID) == "" {
		st.setLastDiffOIDLocked(defaultDiffSessionID, oid)
	}
	return nil
}

// RecordPreMutation ensures a baseline snapshot exists before a mutating tool
// modifies files in repoDir, without discarding previously un-diffed changes.
func (m *CheckpointManager) RecordPreMutation(ctx context.Context, repoDir string) error {
	return m.EnsureProjectOpen(ctx, repoDir)
}

// CreateSyntheticSnapshot snapshots the full working tree (tracked edits,
// deletions, and untracked non-ignored files) into the manager's isolated
// temporary object store without mutating the repository's real index or objects.
func (m *CheckpointManager) CreateSyntheticSnapshot(ctx context.Context, repoDir string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}
	st, err := m.getOrCreateState(dir)
	if err != nil {
		return "", err
	}

	st.opMu.Lock()
	defer st.opMu.Unlock()
	if st.closed {
		return "", ErrManagerClosed
	}
	return m.createSnapshotLocked(ctx, st)
}

type showDiffPlan struct {
	since        string
	sessionID    string
	pathSpec     string
	advance      bool
	includePatch bool
	baseOID      string
	currentOID   string
}

func normalizeShowDiff(dir string, req ShowDiffRequest) (showDiffPlan, error) {
	since := req.Since
	if since == "" {
		since = SinceLastDiff
	}
	switch since {
	case SinceLastDiff, SinceProjectOpen, SinceGitHead:
	default:
		return showDiffPlan{}, fmt.Errorf("%w: %q", ErrInvalidSince, since)
	}
	plan := showDiffPlan{
		since:        since,
		sessionID:    sanitizeDiffSessionID(req.SessionID),
		advance:      true,
		includePatch: true,
	}
	if req.Path != "" {
		pathSpec, err := validateRepoPath(dir, req.Path)
		if err != nil {
			return showDiffPlan{}, err
		}
		plan.pathSpec = pathSpec
	}
	if req.Advance != nil {
		plan.advance = *req.Advance
	}
	if req.IncludePatch != nil {
		plan.includePatch = *req.IncludePatch
	}
	return plan, nil
}

// ShowDiff computes a diff between the selected baseline (`last_diff`,
// `project_open`, or `git_head`) and a fresh synthetic snapshot of the current
// working tree.
func (m *CheckpointManager) ShowDiff(ctx context.Context, repoDir string, req ShowDiffRequest) (ShowDiffResult, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return ShowDiffResult{}, err
	}
	plan, err := normalizeShowDiff(dir, req)
	if err != nil {
		return ShowDiffResult{}, err
	}
	st, err := m.getOrCreateState(dir)
	if err != nil {
		return ShowDiffResult{}, err
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	if st.closed {
		return ShowDiffResult{}, ErrManagerClosed
	}
	plan.currentOID, err = m.createSnapshotLocked(ctx, st)
	if err != nil {
		return ShowDiffResult{}, err
	}
	plan.baseOID, err = m.resolveBaseOIDLocked(ctx, st, plan.since, plan.sessionID)
	if err != nil {
		return ShowDiffResult{}, err
	}
	objEnv := snapshotObjectEnv(st.tempObjDir, st.realObjDir)
	stat, patch, err := m.runShowDiffGit(ctx, st, objEnv, plan)
	if err != nil {
		return ShowDiffResult{}, err
	}
	res := m.assembleShowDiffResult(plan, stat, patch, req.MaxTokens)
	if plan.advance {
		st.setLastDiffOIDLocked(plan.sessionID, plan.currentOID)
		res.Advanced = true
	}
	return res, nil
}

func (m *CheckpointManager) runShowDiffGit(ctx context.Context, st *repoCheckpointState, objEnv []string, plan showDiffPlan) (string, string, error) {
	diffBaseArgs := []string{
		"diff",
		"--no-ext-diff",
		"--no-textconv",
		"--diff-algorithm=histogram",
		"--find-renames",
	}
	runOpts := gitRunOpts{
		topArgs:  []string{"--literal-pathspecs"},
		extraEnv: objEnv,
	}
	statArgs := append(slices.Clone(diffBaseArgs), "--stat", plan.baseOID, plan.currentOID)
	if plan.pathSpec != "" {
		statArgs = append(statArgs, "--", plan.pathSpec)
	}
	statRes, err := runGit(ctx, st.repoDir, runOpts, statArgs...)
	if err != nil {
		return "", "", fmt.Errorf("git diff --stat: %w", err)
	}
	stat := strings.TrimRight(statRes.stdout, "\r\n")
	if !plan.includePatch {
		return stat, "", nil
	}
	patchArgs := append(slices.Clone(diffBaseArgs), plan.baseOID, plan.currentOID)
	if plan.pathSpec != "" {
		patchArgs = append(patchArgs, "--", plan.pathSpec)
	}
	patchRes, err := runGit(ctx, st.repoDir, runOpts, patchArgs...)
	if err != nil {
		return "", "", fmt.Errorf("git diff: %w", err)
	}
	return stat, strings.TrimRight(patchRes.stdout, "\r\n"), nil
}

func (m *CheckpointManager) assembleShowDiffResult(plan showDiffPlan, stat, patch string, maxTokens int) ShowDiffResult {
	hasChanges := strings.TrimSpace(stat) != "" || strings.TrimSpace(patch) != ""
	res := ShowDiffResult{
		Since:      plan.since,
		BaseOID:    plan.baseOID,
		CurrentOID: plan.currentOID,
		Stat:       stat,
		HasChanges: hasChanges,
	}
	switch {
	case !hasChanges:
		res.Text = "No changes."
	case !plan.includePatch:
		res.Text = stat
	case exceedsInlinePatch(patch):
		res.Text, res.Patch, res.Spilled, res.Artifact = m.formatOversizedPatch(plan.sessionID, stat, patch, maxTokens)
	default:
		res.Patch = patch
		res.Text = patch
		if stat != "" {
			res.Text = stat + "\n\n" + patch
		}
	}
	return res
}

func (m *CheckpointManager) formatOversizedPatch(sessionID, stat, patch string, maxTokens int) (text, outPatch string, spilled bool, ref *artifact.ArtifactRef) {
	previewTokens := maxTokens
	if previewTokens <= 0 {
		previewTokens = defaultSpillPreviewTok
	}

	if m.artifacts != nil {
		artRef, err := m.artifacts.Spill(sessionID, []byte(patch))
		if err == nil {
			preview, _ := budget.TruncateTokens(patch, previewTokens)
			var b strings.Builder
			if stat != "" {
				b.WriteString(stat)
				b.WriteString("\n\n")
			}
			b.WriteString(preview)
			b.WriteString("\n\n[raw: ")
			b.WriteString(artRef.URI)
			b.WriteString("]")
			return b.String(), preview, true, &artRef
		}
	}

	// Fallback when artifact store is nil or spill fails: keep bounded preview.
	preview, _ := budget.TruncateTokens(patch, previewTokens)
	if stat != "" {
		return stat + "\n\n" + preview, preview, false, nil
	}
	return preview, preview, false, nil
}

func (m *CheckpointManager) getOrCreateState(absRepoDir string) (*repoCheckpointState, error) {
	key := canonicalRepoKey(absRepoDir)

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrManagerClosed
	}
	if st, ok := m.repos[key]; ok {
		m.mu.RUnlock()
		return st, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}
	if st, ok := m.repos[key]; ok {
		return st, nil
	}
	st := &repoCheckpointState{repoDir: absRepoDir}
	m.repos[key] = st
	return st, nil
}

func (m *CheckpointManager) ensureTempObjectStoreLocked(ctx context.Context, st *repoCheckpointState) error {
	if st.realObjDir == "" {
		res, err := runGit(ctx, st.repoDir, gitRunOpts{}, "rev-parse", "--git-path", "objects")
		if err != nil {
			return fmt.Errorf("resolve git objects directory: %w", err)
		}
		objPath := StripWindowsVerbatimPrefix(strings.TrimSpace(res.stdout))
		if objPath == "" {
			return errors.New("git rev-parse --git-path objects returned empty path")
		}
		if !filepath.IsAbs(objPath) {
			objPath = filepath.Join(st.repoDir, objPath)
		}
		st.realObjDir = StripWindowsVerbatimPrefix(filepath.Clean(objPath))
	}
	if st.tempObjDir == "" {
		tmpDir, err := os.MkdirTemp("", "webjjonku-gitobj-*")
		if err != nil {
			return fmt.Errorf("create temp git object directory: %w", err)
		}
		st.tempObjDir = StripWindowsVerbatimPrefix(tmpDir)
	}
	return nil
}

func (m *CheckpointManager) createSnapshotLocked(ctx context.Context, st *repoCheckpointState) (string, error) {
	if err := m.ensureTempObjectStoreLocked(ctx, st); err != nil {
		return "", err
	}

	// Step 1: Read current real index entries without modifying .git/index.
	lsRes, err := runGit(ctx, st.repoDir, gitRunOpts{}, "ls-files", "--stage", "-z")
	if err != nil {
		return "", fmt.Errorf("git ls-files --stage -z: %w", err)
	}

	// Step 2: Create a disposable temp index file for this single snapshot.
	idxDir, err := os.MkdirTemp("", "webjjonku-gitidx-*")
	if err != nil {
		return "", fmt.Errorf("create temp git index dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(idxDir)
	}()
	tempIndex := StripWindowsVerbatimPrefix(filepath.Join(idxDir, "index"))

	snapEnv := append(snapshotObjectEnv(st.tempObjDir, st.realObjDir),
		"GIT_INDEX_FILE="+tempIndex,
		"GIT_AUTHOR_NAME="+syntheticAuthorName,
		"GIT_AUTHOR_EMAIL="+syntheticAuthorEmail,
		"GIT_AUTHOR_DATE="+syntheticAuthorDate,
		"GIT_COMMITTER_NAME="+syntheticAuthorName,
		"GIT_COMMITTER_EMAIL="+syntheticAuthorEmail,
		"GIT_COMMITTER_DATE="+syntheticAuthorDate,
	)

	if _, err := runGit(ctx, st.repoDir, gitRunOpts{extraEnv: snapEnv}, "read-tree", "--empty"); err != nil {
		return "", fmt.Errorf("git read-tree --empty: %w", err)
	}

	if len(lsRes.stdout) > 0 {
		if _, err := runGit(ctx, st.repoDir, gitRunOpts{
			extraEnv: snapEnv,
			stdin:    bytes.NewBufferString(lsRes.stdout),
		}, "update-index", "-z", "--index-info"); err != nil {
			return "", fmt.Errorf("git update-index --index-info: %w", err)
		}
	}

	if _, err := runGit(ctx, st.repoDir, gitRunOpts{extraEnv: snapEnv}, "add", "-A"); err != nil {
		return "", fmt.Errorf("git add -A (synthetic): %w", err)
	}

	treeRes, err := runGit(ctx, st.repoDir, gitRunOpts{extraEnv: snapEnv}, "write-tree")
	if err != nil {
		return "", fmt.Errorf("git write-tree: %w", err)
	}
	treeOID := strings.TrimSpace(treeRes.stdout)
	if treeOID == "" {
		return "", errors.New("git write-tree returned empty OID")
	}

	commitRes, err := runGit(ctx, st.repoDir, gitRunOpts{extraEnv: snapEnv}, "commit-tree", treeOID, "-m", "snapshot")
	if err != nil {
		return "", fmt.Errorf("git commit-tree: %w", err)
	}
	commitOID := strings.TrimSpace(commitRes.stdout)
	if commitOID == "" {
		return "", errors.New("git commit-tree returned empty OID")
	}
	return commitOID, nil
}

func (m *CheckpointManager) resolveBaseOIDLocked(ctx context.Context, st *repoCheckpointState, since, sessionID string) (string, error) {
	switch since {
	case SinceGitHead:
		if oid, err := resolveHeadOID(ctx, st.repoDir); err == nil {
			return oid, nil
		}
		return resolveEmptyTreeOID(ctx, st.repoDir), nil

	case SinceProjectOpen:
		if st.projectOpenOID != "" {
			return st.projectOpenOID, nil
		}
		if oid, err := resolveHeadOID(ctx, st.repoDir); err == nil {
			return oid, nil
		}
		return resolveEmptyTreeOID(ctx, st.repoDir), nil

	case SinceLastDiff:
		if oid := st.getLastDiffOIDLocked(sessionID); oid != "" {
			return oid, nil
		}
		if st.projectOpenOID != "" {
			return st.projectOpenOID, nil
		}
		if oid, err := resolveHeadOID(ctx, st.repoDir); err == nil {
			return oid, nil
		}
		return resolveEmptyTreeOID(ctx, st.repoDir), nil

	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidSince, since)
	}
}

func snapshotObjectEnv(tempObjDir, realObjDir string) []string {
	altDirs := realObjDir
	if existing := strings.TrimSpace(os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES")); existing != "" {
		altDirs = realObjDir + string(os.PathListSeparator) + existing
	}
	return []string{
		"GIT_OBJECT_DIRECTORY=" + tempObjDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + altDirs,
	}
}

func canonicalRepoKey(absRepoDir string) string {
	if resolved, err := filepath.EvalSymlinks(absRepoDir); err == nil {
		return StripWindowsVerbatimPrefix(filepath.Clean(resolved))
	}
	return StripWindowsVerbatimPrefix(filepath.Clean(absRepoDir))
}

func exceedsInlinePatch(patch string) bool {
	if len(patch) > artifact.InlineMaxBytes {
		return true
	}
	if patch == "" {
		return false
	}
	lines := strings.Count(patch, "\n") + 1
	return lines > artifact.InlineMaxLines
}

func isDiffSessionByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '-'
}

func sanitizeDiffSessionID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultDiffSessionID
	}

	var b strings.Builder
	b.Grow(len(trimmed))
	hasAllowed := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if isDiffSessionByte(c) {
			hasAllowed = true
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if !hasAllowed {
		return defaultDiffSessionID
	}

	cleaned := b.String()
	if strings.Contains(cleaned, "..") {
		return defaultDiffSessionID
	}
	if len(cleaned) > maxDiffSessionIDBytes {
		cleaned = cleaned[:maxDiffSessionIDBytes]
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return defaultDiffSessionID
	}
	return cleaned
}
