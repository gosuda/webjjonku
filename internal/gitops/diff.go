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
	"sync/atomic"
	"time"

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

// projectOpen is the first snapshot of a repository, which runs in the background.
type projectOpen struct {
	workTree string        // Git reads all files in it, also those outside the project
	done     chan struct{} // closed at the end of the snapshot
	err      error         // valid after done
	cancel   context.CancelCauseFunc
	inVain   atomic.Bool // a change waited for this one and gave up
}

func (o *projectOpen) ended() bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

type repoCheckpointState struct {
	repoDir string
	open    *projectOpen // guarded by CheckpointManager.mu

	idle           chan struct{} // holds one value while no snapshot/diff operation runs, and guards the fields below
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

	ctx        context.Context // ends when Close begins
	cancel     context.CancelFunc
	background sync.WaitGroup // first snapshots; Go only under mu and before closed

	mu     sync.RWMutex // guards repos and closed
	closed bool
	repos  map[string]*repoCheckpointState
}

// NewCheckpointManager creates a thread-safe CheckpointManager. If artifacts is
// non-nil, oversized unified patches (> 16 KiB or > 200 lines) are spilled to
// artifact://N losslessly.
func NewCheckpointManager(artifacts *artifact.Store) *CheckpointManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &CheckpointManager{
		artifacts: artifacts,
		ctx:       ctx,
		cancel:    cancel,
		repos:     make(map[string]*repoCheckpointState),
	}
}

// Close stops all running Git operations of the manager and removes all temporary Git
// object directories. Close is safe to call multiple times.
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
	m.cancel()
	m.background.Wait()

	var errs []error
	for _, st := range repos {
		<-st.idle
		if st.tempObjDir != "" {
			if err := os.RemoveAll(st.tempObjDir); err != nil {
				errs = append(errs, fmt.Errorf("remove temp git objects %q: %w", st.tempObjDir, err))
			}
			st.tempObjDir = ""
		}
		st.idle <- struct{}{}
	}
	return errors.Join(errs...)
}

// Wait controls how the operations of one call wait for other operations on the same
// repository, and tells what happened. One call uses it at a time.
type Wait struct {
	End  time.Time       // the limit for all of them together
	Gone <-chan struct{} // closes when nobody needs the answer any more, or nil

	// Again is set after RecordPreMutation waited and returned ErrWaited. The call changed
	// nothing yet, so it can start again, and must check everything again.
	Again bool
	// Refused is set after the wait was too long.
	Refused bool

	known []*projectOpen // the call waited for them, so it does not try them again
}

type waitCtxKey struct{}

func waitOf(ctx context.Context) *Wait {
	w, _ := ctx.Value(waitCtxKey{}).(*Wait)
	return w
}

// ContextWithWait makes all operations under ctx wait as w says.
func ContextWithWait(ctx context.Context, w *Wait) context.Context {
	return context.WithValue(ctx, waitCtxKey{}, w)
}

// wait returns nil when ready gives a value. It gives up when the caller or the manager
// ends, and at the limits of ContextWithWait.
func (m *CheckpointManager) wait(ctx context.Context, ready <-chan struct{}) error {
	var gone <-chan struct{}
	if w := waitOf(ctx); w != nil {
		gone = w.Gone
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, w.End)
		defer cancel()
	}
	select {
	case <-ready:
		return nil
	default:
	}
	select {
	case <-ready:
		return nil
	case <-m.ctx.Done():
		return ErrManagerClosed
	case <-gone:
		return ErrSnapshotPending
	case <-ctx.Done():
		return ErrSnapshotPending
	}
}

// begin waits until no other operation uses the repository. The operation must use the
// returned context, which also ends when the manager closes, and must call release.
func (m *CheckpointManager) begin(ctx context.Context, st *repoCheckpointState) (_ context.Context, release func(), _ error) {
	if err := m.wait(ctx, st.idle); err != nil {
		return nil, nil, err
	}
	if m.ctx.Err() != nil {
		st.idle <- struct{}{}
		return nil, nil, ErrManagerClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		st.idle <- struct{}{}
	}, nil
}

// StartProjectOpen starts the initial synthetic snapshot for repoDir if there is none,
// and does not wait for it: Git reads every file of the repository for it.
func (m *CheckpointManager) StartProjectOpen(ctx context.Context, repoDir string) error {
	_, err := m.startProjectOpen(ctx, repoDir)
	return err
}

func (m *CheckpointManager) startProjectOpen(ctx context.Context, repoDir string) (*projectOpen, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return nil, err
	}
	st, err := m.getOrCreateState(dir)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}
	last, w := st.open, waitOf(ctx)
	if last != nil && (!last.ended() || last.err == nil || last.inVain.Load() || w != nil && slices.Contains(w.known, last)) {
		return last, nil
	}
	open := &projectOpen{workTree: workTree(canonicalRepoKey(dir)), done: make(chan struct{})}
	st.open = open
	// The snapshot is for all callers, so it does not end with this one.
	ctx, open.cancel = context.WithCancelCause(ContextWithEnv(m.ctx, envFromContext(ctx)))
	m.background.Go(func() {
		defer close(open.done)
		defer open.cancel(nil)
		open.err = m.takeProjectOpen(ctx, st)
		if errors.Is(context.Cause(ctx), errProjectClosed) {
			open.err = errProjectClosed
		}
	})
	return open, nil
}

// CloseProjects stops the first snapshots of the folders that are not open any more. A
// complete one stays, for the case that the folder opens again.
func (m *CheckpointManager) CloseProjects(isOpen func(dir string) bool) {
	running := map[*repoCheckpointState]*projectOpen{}
	m.mu.RLock()
	for _, st := range m.repos {
		if st.open != nil && !(st.open.ended() && st.open.err == nil) {
			running[st] = st.open
		}
	}
	m.mu.RUnlock()
	for st, open := range running {
		if isOpen(st.repoDir) {
			continue
		}
		open.cancel(errProjectClosed)
		m.mu.Lock()
		if st.open == open {
			st.open = nil
		}
		m.mu.Unlock()
	}
}

// EnsureProjectOpen waits until the initial synthetic snapshot for repoDir is recorded,
// and starts it if necessary.
func (m *CheckpointManager) EnsureProjectOpen(ctx context.Context, repoDir string) error {
	open, err := m.startProjectOpen(ctx, repoDir)
	if err != nil {
		return err
	}
	return m.waitProjectOpen(ctx, open)
}

func (m *CheckpointManager) waitProjectOpen(ctx context.Context, open *projectOpen) error {
	if err := m.wait(ctx, open.done); err != nil {
		return err
	}
	return open.err
}

func (m *CheckpointManager) takeProjectOpen(ctx context.Context, st *repoCheckpointState) error {
	ctx, release, err := m.begin(ctx, st)
	if err != nil {
		return err
	}
	defer release()
	oid, err := m.createSnapshotLocked(ctx, st)
	if m.ctx.Err() != nil {
		return ErrManagerClosed
	}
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
// modifies files in repoDir, without discarding previously un-diffed changes. After an
// error the tool must change nothing: a later snapshot would hide its changes. So it also
// waits for the first snapshots of other projects that read the files of repoDir. With
// the snapshots, a change waits for no diff, which has its base already. A folder
// that can have no snapshot, for example because it has no repository, is no error. Git
// gets another chance at each call after a failure, but not after one that needed so long
// that a change gave up. Then git_head is the base of the diffs.
func (m *CheckpointManager) RecordPreMutation(ctx context.Context, repoDir string) error {
	if err := m.StartProjectOpen(ctx, repoDir); errors.Is(err, ErrManagerClosed) {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	w, waited := waitOf(ctx), false
	for _, open := range m.opensWith(repoDir) {
		if open.ended() {
			continue
		}
		err := m.waitProjectOpen(ctx, open)
		if pending := errors.Is(err, ErrSnapshotPending); pending || errors.Is(err, ErrManagerClosed) {
			if w != nil && pending {
				w.Refused = true
				if !time.Now().Before(w.End) {
					open.inVain.Store(true)
				}
			}
			return fmt.Errorf("nothing was changed: %w", err)
		}
		if w != nil {
			w.known, waited = append(w.known, open), true
		}
	}
	if waited {
		w.Again = true
		return fmt.Errorf("nothing was changed: %w", ErrWaited)
	}
	return nil
}

// opensWith returns the first snapshots that read files in dir.
func (m *CheckpointManager) opensWith(dir string) []*projectOpen {
	dir = canonicalRepoKey(dir)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var opens []*projectOpen
	for _, st := range m.repos {
		if st.open != nil && (inside(st.open.workTree, dir) || inside(dir, st.open.workTree)) {
			opens = append(opens, st.open)
		}
	}
	return opens
}

func inside(parent, dir string) bool {
	rel, err := filepath.Rel(parent, dir)
	return err == nil && filepath.IsLocal(rel)
}

// workTree returns the folder of the repository that dir belongs to, or dir.
func workTree(dir string) string {
	for at := dir; ; at = filepath.Dir(at) {
		if _, err := os.Lstat(filepath.Join(at, ".git")); err == nil {
			return at
		}
		if at == filepath.Dir(at) {
			return dir
		}
	}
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

	ctx, release, err := m.begin(ctx, st)
	if err != nil {
		return "", err
	}
	defer release()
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
	m.mu.RLock()
	open := st.open
	m.mu.RUnlock()
	if open != nil {
		if err := m.wait(ctx, open.done); err != nil {
			return ShowDiffResult{}, err
		}
	}
	ctx, release, err := m.begin(ctx, st)
	if err != nil {
		return ShowDiffResult{}, err
	}
	defer release()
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
	st := &repoCheckpointState{repoDir: absRepoDir, idle: make(chan struct{}, 1)}
	st.idle <- struct{}{}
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
