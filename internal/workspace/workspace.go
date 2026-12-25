package workspace

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/settings"
)

const (
	// MaxSymlinkHops is the maximum number of symlink expansions permitted while
	// resolving a single workspace path.
	MaxSymlinkHops = 16
	// MaxChatSessions is the in-memory LRU cap for per-chat active workspace overrides.
	MaxChatSessions = 1024
)

var (
	// ErrEmptyPath indicates an empty or whitespace-only path was supplied.
	ErrEmptyPath = errors.New("workspace path is empty")
	// ErrInvalidPath indicates a malformed path such as one containing a NUL byte.
	ErrInvalidPath = errors.New("workspace path is invalid")
	// ErrOutsideWorkspace indicates a path resolves outside all allowed roots.
	ErrOutsideWorkspace = errors.New("path is outside allowed workspace roots")
	// ErrSensitivePath indicates a path matches the OS sensitive path denylist.
	ErrSensitivePath = errors.New("path is on the sensitive path denylist")
	// ErrSymlinkLoop indicates symlink resolution exceeded MaxSymlinkHops.
	ErrSymlinkLoop = errors.New("symlink resolution exceeded hop limit")
	// ErrNoActiveRoot indicates a relative path was requested with no active root bound.
	ErrNoActiveRoot = errors.New("no active workspace root is set")
	// ErrRootNotFound indicates a requested root is not registered with the manager.
	ErrRootNotFound = errors.New("workspace root not found")
	// ErrWriteDenied indicates a write target is blocked by security policy.
	ErrWriteDenied = errors.New("write to protected git path is denied while shell is disabled")
	// ErrClosed indicates the workspace manager has already been closed.
	ErrClosed = errors.New("workspace manager is closed")
)

// RootInfo describes the active workspace root after binding or switching.
type RootInfo struct {
	Path     string
	Worktree bool
}

// Mount describes an attached workspace directory with its unique short alias,
// canonical root path, optional git identity summary, and in-memory shell env snapshot.
type Mount struct {
	ID       string   `json:"id"`
	Alias    string   `json:"alias"`
	Root     string   `json:"root"`
	Env      []string `json:"-"`
	GitName  string   `json:"gitName,omitempty"`
	GitEmail string   `json:"gitEmail,omitempty"`
	// Target is the settings.Target of Root when the folder opened. Root can become a link
	// to another folder later.
	Target string `json:"-"`
}

// ResolvedPath is a verified canonical path contained inside an allowed workspace root.
type ResolvedPath struct {
	Root    string
	Alias   string
	RelPath string
	AbsPath string
	Exists  bool
}

// WorktreeCreator creates an isolated detached worktree for rootPath and returns its path.
type WorktreeCreator func(ctx context.Context, rootPath string) (string, error)

// WorktreePreparer returns a new checkout and an optional abort function owned by its creator.
type WorktreePreparer func(ctx context.Context, rootPath string) (path string, abort func() error, err error)

// ChatRootSaver stages a record and calls publish with only its atomic commit.
// Once publish succeeds the selection is committed, even if cleanup fails.
type ChatRootSaver func(ctx context.Context, chatID, root string, publish func(commit func() error) error) error

type managerConfig struct {
	configDir       string
	prepareWorktree WorktreePreparer
	saveChatRoot    ChatRootSaver
}

// Option configures a workspace Manager.
type Option func(*managerConfig)

// WithConfigDir overrides the WebJjonku configuration directory added to the sensitive denylist.
func WithConfigDir(dir string) Option {
	return func(cfg *managerConfig) {
		cfg.configDir = dir
	}
}

// WithWorktreeCreator configures the callback used by SetActiveRoot when createWorktree is true.
func WithWorktreeCreator(fn WorktreeCreator) Option {
	if fn == nil {
		return WithWorktreePreparer(nil)
	}
	return WithWorktreePreparer(func(ctx context.Context, root string) (string, func() error, error) {
		path, err := fn(ctx, root)
		return path, nil, err
	})
}

func WithWorktreePreparer(prepare WorktreePreparer) Option {
	return func(cfg *managerConfig) {
		cfg.prepareWorktree = prepare
	}
}

func WithChatRootSaver(save ChatRootSaver) Option {
	return func(cfg *managerConfig) {
		cfg.saveChatRoot = save
	}
}

// Manager enforces multi-root workspace confinement, cached *os.Root handle pooling,
// symlink hop limits, per-chat active root isolation, and sensitive path filtering.
type Manager struct {
	mu               sync.RWMutex // guards roots, mounts, activeRoot, openRoots, workspaceChanged, sessions, closed
	roots            []string
	mounts           []*Mount
	mountSeq         uint64
	activeRoot       string
	openRoots        map[string]*os.Root
	workspaceChanged bool
	sessions         map[string]*chatRootState
	sessionOrder     *list.List // front = MRU, back = LRU; Value = *chatRootState
	closed           bool

	env             sensitiveEnv
	prepareWorktree WorktreePreparer
	saveChatRoot    ChatRootSaver
}

// NewManager creates a workspace Manager validated against existing directories
// and the OS sensitive path denylist. If activeRoot is empty and roots is non-empty,
// activeRoot defaults to the canonical first root.
func NewManager(roots []string, activeRoot string, opts ...Option) (*Manager, error) {
	var cfg managerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	env := currentSensitiveEnv(cfg.configDir)

	m := &Manager{
		roots:           make([]string, 0, len(roots)),
		openRoots:       make(map[string]*os.Root),
		sessions:        make(map[string]*chatRootState),
		sessionOrder:    list.New(),
		env:             env,
		prepareWorktree: cfg.prepareWorktree,
		saveChatRoot:    cfg.saveChatRoot,
	}

	for _, rawRoot := range roots {
		canon, err := m.validateExistingDir(rawRoot)
		if err != nil {
			return nil, fmt.Errorf("validate root %q: %w", rawRoot, err)
		}
		if !m.hasRootLocked(canon) {
			m.roots = append(m.roots, canon)
			m.mounts = append(m.mounts, &Mount{
				ID:     "static:" + canon,
				Alias:  m.uniqueAliasLocked(filepath.Base(canon)),
				Root:   canon,
				Target: settings.Target(canon),
			})
		}
	}

	if activeRoot != "" {
		canonActive, err := m.validateExistingDir(activeRoot)
		if err != nil {
			return nil, fmt.Errorf("validate active root %q: %w", activeRoot, err)
		}
		if _, _, ok := m.matchAllowedRootLocked(canonActive); !ok {
			return nil, fmt.Errorf("active root %q: %w", canonActive, ErrOutsideWorkspace)
		}
		m.activeRoot = canonActive
	} else if len(m.roots) > 0 {
		m.activeRoot = m.roots[0]
	}

	return m, nil
}

// Roots returns a snapshot copy of all allowed canonical workspace roots.
func (m *Manager) Roots() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, len(m.roots))
	copy(out, m.roots)
	return out
}

// AddRoot validates, canonicalizes, and registers a directory as an allowed root.
func (m *Manager) AddRoot(dir string) (string, error) {
	canon, err := m.validateExistingDir(dir)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", ErrClosed
	}
	if !m.hasRootLocked(canon) {
		m.roots = append(m.roots, canon)
		m.mounts = append(m.mounts, &Mount{
			ID:     "static:" + canon,
			Alias:  m.uniqueAliasLocked(filepath.Base(canon)),
			Root:   canon,
			Target: settings.Target(canon),
		})
	}
	return canon, nil
}

// RemoveRoot unregisters an allowed root, closes cached *os.Root handles no longer
// covered by remaining roots, and updates activeRoot if it is no longer covered.
func (m *Manager) RemoveRoot(dir string) error {
	if err := checkBasicPath(dir); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}

	idx := -1
	if canon, _, err := resolvePath(dir); err == nil {
		idx = m.findRootIndexLocked(canon)
	}
	if idx < 0 {
		if absPath, err := filepath.Abs(dir); err == nil {
			idx = m.findRootIndexLocked(filepath.Clean(absPath))
		}
	}
	if idx < 0 {
		return fmt.Errorf("%q: %w", dir, ErrRootNotFound)
	}

	return m.removeRootLocked(idx)
}

func (m *Manager) removeRootLocked(idx int) error {
	m.roots = slices.Delete(m.roots, idx, idx+1)

	var closeErrs []error
	for cachedPath, handle := range m.openRoots {
		if _, _, ok := m.matchAllowedRootLocked(cachedPath); !ok {
			if err := handle.Close(); err != nil {
				closeErrs = append(closeErrs, err)
			}
			delete(m.openRoots, cachedPath)
		}
	}

	if m.activeRoot != "" {
		if _, _, ok := m.matchAllowedRootLocked(m.activeRoot); !ok {
			if len(m.roots) > 0 {
				m.activeRoot = m.roots[0]
			} else {
				m.activeRoot = ""
			}
			m.workspaceChanged = true
		}
	}
	m.pruneInvalidSessionRootsLocked()

	return errors.Join(closeErrs...)
}

// OpenRoot returns a cached kernel-confined *os.Root handle for rootPath (or the
// active root when rootPath is empty). Callers must not close the returned *os.Root;
// handles are owned by the Manager and closed on RemoveRoot or Close.
func (m *Manager) OpenRoot(rootPath string) (*os.Root, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrClosed
	}
	target := rootPath
	if target == "" {
		target = m.activeRoot
	}
	m.mu.RUnlock()

	if target == "" {
		return nil, ErrNoActiveRoot
	}
	canon, err := m.validateExistingDir(target)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrClosed
	}
	_, _, allowed := m.matchAllowedRootLocked(canon)
	if !allowed && !samePath(m.activeRoot, canon, m.env.goos) {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
	}
	if existing, ok := m.openRoots[canon]; ok {
		m.mu.RUnlock()
		return existing, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if _, _, stillAllowed := m.matchAllowedRootLocked(canon); !stillAllowed && !samePath(m.activeRoot, canon, m.env.goos) {
		return nil, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
	}
	if existing, ok := m.openRoots[canon]; ok {
		return existing, nil
	}
	opened, err := os.OpenRoot(canon)
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", canon, err)
	}
	m.openRoots[canon] = opened
	return opened, nil
}

// Close closes all cached *os.Root handles and marks the manager closed.
// Calling Close more than once is safe and returns nil on subsequent calls.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true

	var errs []error
	for k, handle := range m.openRoots {
		if err := handle.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close root %q: %w", k, err))
		}
		delete(m.openRoots, k)
	}
	return errors.Join(errs...)
}

// IsSensitivePath reports whether path matches this manager's OS sensitive path denylist.
func (m *Manager) IsSensitivePath(p string) bool {
	return isSensitivePathForEnv(p, m.env)
}

// ResolvePath resolves relOrAbs (relative to activeRoot, or absolute within any allowed root),
// follows symlinks and dangling-symlink ancestors up to MaxSymlinkHops, enforces containment
// within allowed roots, and rejects paths on the OS sensitive path denylist.
func (m *Manager) ResolvePath(relOrAbs string) (ResolvedPath, error) {
	return m.ResolvePathFor(chatctx.DefaultID, relOrAbs)
}

// ResolvePathFor resolves relOrAbs using chatID's active workspace root.
func (m *Manager) ResolvePathFor(chatID, relOrAbs string) (ResolvedPath, error) {
	if err := checkBasicPath(relOrAbs); err != nil {
		return ResolvedPath{}, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ResolvedPath{}, ErrClosed
	}
	active := m.activeRootForLocked(chatID)
	rootsCopy := make([]string, len(m.roots))
	copy(rootsCopy, m.roots)
	mountsCopy := make([]Mount, 0, len(m.mounts))
	for _, mt := range m.mounts {
		mountsCopy = append(mountsCopy, Mount{ID: mt.ID, Alias: mt.Alias, Root: mt.Root})
	}
	m.mu.RUnlock()

	var rawCandidate string
	if filepath.IsAbs(relOrAbs) {
		rawCandidate = relOrAbs
	} else {
		// Support multi-mount alias prefix routing (e.g. "backend/src/main.go" or "backend")
		// when multiple mounts are attached and the prefix matches an attached mount alias
		// rather than an existing subdirectory inside activeRoot.
		if aliasRoot, aliasRel, ok := matchMountAliasPrefix(mountsCopy, active, relOrAbs); ok {
			if aliasRel == "" || aliasRel == "." {
				rawCandidate = aliasRoot
			} else {
				rawCandidate = joinRaw(aliasRoot, aliasRel)
			}
		} else {
			if active == "" {
				return ResolvedPath{}, ErrNoActiveRoot
			}
			// Keep raw relative segments so symlinks are expanded before ".." collapses them.
			rawCandidate = joinRaw(active, relOrAbs)
		}
	}

	return m.finalizeResolvedPath(relOrAbs, rawCandidate, rootsCopy, mountsCopy, active)
}

func (m *Manager) resolveRelativeToFor(chatID, baseRoot, rel string) (ResolvedPath, error) {
	if err := checkBasicPath(rel); err != nil {
		return ResolvedPath{}, err
	}
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ResolvedPath{}, ErrClosed
	}
	active := m.activeRootForLocked(chatID)
	rootsCopy := make([]string, len(m.roots))
	copy(rootsCopy, m.roots)
	mountsCopy := make([]Mount, 0, len(m.mounts))
	for _, mt := range m.mounts {
		mountsCopy = append(mountsCopy, Mount{ID: mt.ID, Alias: mt.Alias, Root: mt.Root})
	}
	m.mu.RUnlock()
	return m.finalizeResolvedPath(rel, joinRaw(baseRoot, rel), rootsCopy, mountsCopy, active)
}

func (m *Manager) finalizeResolvedPath(origInput, rawCandidate string, rootsCopy []string, mountsCopy []Mount, active string) (ResolvedPath, error) {
	canonical, exists, err := resolvePath(rawCandidate)
	if err != nil {
		return ResolvedPath{}, err
	}

	matchedRoot, relPath, ok := matchAllowedRoot(rootsCopy, active, canonical, m.env.goos)
	if !ok {
		return ResolvedPath{}, fmt.Errorf("%q: %w", origInput, ErrOutsideWorkspace)
	}
	if isSensitivePathForEnv(canonical, m.env) {
		return ResolvedPath{}, fmt.Errorf("%q: %w", origInput, ErrSensitivePath)
	}

	alias := ""
	for _, mt := range mountsCopy {
		if mt.Root == matchedRoot {
			alias = mt.Alias
			break
		}
	}

	return ResolvedPath{
		Root:    matchedRoot,
		Alias:   alias,
		RelPath: relPath,
		AbsPath: canonical,
		Exists:  exists,
	}, nil
}

func matchMountAliasPrefix(mounts []Mount, activeRoot, rel string) (root, rest string, ok bool) {
	if len(mounts) <= 1 {
		return "", "", false
	}
	norm := strings.ReplaceAll(rel, `\`, "/")
	norm = strings.TrimPrefix(norm, "./")
	first, after, hasSlash := strings.Cut(norm, "/")
	if first == "" || first == "." || first == ".." {
		return "", "", false
	}
	var matched *Mount
	for i := range mounts {
		if mounts[i].Alias == first {
			matched = &mounts[i]
			break
		}
	}
	if matched == nil {
		return "", "", false
	}
	// If activeRoot itself contains a real child named `first` (and isn't the matched mount itself),
	// keep activeRoot precedence unless the caller passes explicit workspace parameter.
	if activeRoot != "" && activeRoot != matched.Root {
		if _, err := os.Lstat(filepath.Join(activeRoot, first)); err == nil {
			return "", "", false
		}
	}
	if !hasSlash {
		return matched.Root, ".", true
	}
	return matched.Root, after, true
}

// CheckWriteAllowed enforces write restrictions for git metadata when shell execution
// is disabled (allowShell == false). It delegates to the package-level CheckWriteAllowed.
func (m *Manager) CheckWriteAllowed(relPath string, allowShell bool) error {
	return CheckWriteAllowed(relPath, allowShell)
}

// CheckWriteAllowed enforces write restrictions for git metadata when shell execution
// is disabled (allowShell == false). Under --no-shell, it rejects writes to .git/config,
// .git/config.*, .git/hooks, .git/hooks/**, .git/modules/**/{config,config.*,hooks,hooks/**},
// and .git/worktrees/<name>/{config,config.*,hooks,hooks/**} (case-insensitive segments with
// Windows trailing dot/space normalization), and any NTFS Alternate Data Stream (':') in any
// path segment under .git (including .git:stream).
func CheckWriteAllowed(relPath string, allowShell bool) error {
	if strings.ContainsRune(relPath, 0) {
		return fmt.Errorf("%w: NUL byte not allowed", ErrInvalidPath)
	}
	if allowShell {
		return nil
	}

	normalized := strings.ReplaceAll(relPath, `\`, "/")
	cleaned := path.Clean(normalized)
	rawSegs := strings.Split(cleaned, "/")
	segs := make([]string, 0, len(rawSegs))
	for _, s := range rawSegs {
		if s != "" && s != "." {
			segs = append(segs, s)
		}
	}

	if err := checkGitWriteSegments(relPath, segs); err != nil {
		return err
	}

	return nil
}

func checkGitWriteSegments(relPath string, segs []string) error {
	for i, seg := range segs {
		lower := strings.ToLower(seg)
		if before, _, ok := strings.Cut(lower, ":"); ok {
			if normalizeGitSegment(before) == ".git" {
				return fmt.Errorf("%q: %w (NTFS stream on .git)", relPath, ErrWriteDenied)
			}
		}
		if normalizeGitSegment(lower) != ".git" {
			continue
		}

		sub := segs[i+1:]
		for _, child := range sub {
			if strings.ContainsRune(child, ':') {
				return fmt.Errorf("%q: %w (NTFS stream under .git)", relPath, ErrWriteDenied)
			}
		}
		if isProtectedGitSubpath(sub) {
			return fmt.Errorf("%q: %w", relPath, ErrWriteDenied)
		}
	}
	return nil
}

func normalizeGitSegment(seg string) string {
	return strings.TrimRight(strings.ToLower(seg), ". ")
}

func isProtectedGitSubpath(sub []string) bool {
	// Block writing directly to a ".git" file itself (e.g. gitdir: redirect in worktrees/submodules).
	if len(sub) == 0 {
		return true
	}
	if isProtectedGitTarget(sub) {
		return true
	}
	if len(sub) >= 3 {
		head := normalizeGitSegment(sub[0])
		if head == "modules" || head == "worktrees" {
			for j := 2; j < len(sub); j++ {
				if isProtectedGitTarget(sub[j:]) {
					return true
				}
			}
		}
	}
	return false
}

func isProtectedGitTarget(rem []string) bool {
	if len(rem) == 0 {
		return false
	}
	first := normalizeGitSegment(rem[0])
	return first == "hooks" || first == "config" || strings.HasPrefix(first, "config.")
}

func checkBasicPath(p string) error {
	if strings.ContainsRune(p, 0) {
		return fmt.Errorf("%w: NUL byte not allowed", ErrInvalidPath)
	}
	if strings.TrimSpace(p) == "" {
		return ErrEmptyPath
	}
	return nil
}

func (m *Manager) validateExistingDir(raw string) (string, error) {
	if err := checkBasicPath(raw); err != nil {
		return "", err
	}
	canon, exists, err := resolvePath(raw)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("directory %q does not exist", raw)
	}
	fi, err := os.Stat(canon)
	if err != nil {
		return "", fmt.Errorf("stat directory %q: %w", canon, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", canon)
	}
	if isSensitivePathForEnv(canon, m.env) {
		return "", fmt.Errorf("%q: %w", canon, ErrSensitivePath)
	}
	return canon, nil
}

func (m *Manager) hasRootLocked(canon string) bool {
	return m.findRootIndexLocked(canon) >= 0
}

func (m *Manager) findRootIndexLocked(canon string) int {
	for i, r := range m.roots {
		if samePath(r, canon, m.env.goos) {
			return i
		}
	}
	return -1
}

func (m *Manager) matchAllowedRootLocked(canon string) (string, string, bool) {
	return matchAllowedRoot(m.roots, m.activeRoot, canon, m.env.goos)
}

func matchAllowedRoot(roots []string, activeRoot, target, goos string) (string, string, bool) {
	caseInsensitive := isCaseInsensitiveOS(goos)

	// Prefer activeRoot when it is an allowed root (or inside one) and contains target.
	if activeRoot != "" {
		if rel, ok := withinRoot(activeRoot, target, caseInsensitive); ok {
			// Confirm activeRoot itself is still covered by allowed roots.
			for _, r := range roots {
				if _, covered := withinRoot(r, activeRoot, caseInsensitive); covered {
					return activeRoot, rel, true
				}
			}
		}
	}

	bestRoot := ""
	bestRel := ""
	for _, r := range roots {
		rel, ok := withinRoot(r, target, caseInsensitive)
		if !ok {
			continue
		}
		if len(r) > len(bestRoot) {
			bestRoot = r
			bestRel = rel
		}
	}
	if bestRoot != "" {
		return bestRoot, bestRel, true
	}
	return "", "", false
}

func withinRoot(root, target string, caseInsensitive bool) (string, bool) {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)

	cmpRoot := cleanRoot
	cmpTarget := cleanTarget
	if caseInsensitive {
		cmpRoot = strings.ToLower(cmpRoot)
		cmpTarget = strings.ToLower(cmpTarget)
	}

	if cmpTarget == cmpRoot {
		return ".", true
	}

	sep := string(filepath.Separator)
	prefix := cmpRoot
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	if !strings.HasPrefix(cmpTarget, prefix) {
		return "", false
	}

	// Slice cleanTarget using the byte length of the matched prefix in cleanRoot.
	origPrefixLen := len(cleanRoot)
	if !strings.HasSuffix(cleanRoot, sep) {
		origPrefixLen += len(sep)
	}
	if origPrefixLen > len(cleanTarget) {
		return "", false
	}
	rel := cleanTarget[origPrefixLen:]
	return filepath.ToSlash(rel), true
}

func samePath(a, b, goos string) bool {
	if a == "" || b == "" {
		return a == b
	}
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if isCaseInsensitiveOS(goos) {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// resolvePath walks rawPath component-by-component, expanding symlinks
// (including dangling symlinks and symlinked ancestors of missing leaves) up to
// MaxSymlinkHops total expansions.
func resolvePath(rawPath string) (string, bool, error) {
	fullRaw := rawPath
	if !filepath.IsAbs(fullRaw) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false, fmt.Errorf("getwd: %w", err)
		}
		fullRaw = joinRaw(cwd, fullRaw)
	}

	rootPrefix, remaining := splitAbsRootAndParts(fullRaw)
	r := &pathResolver{rootPrefix: rootPrefix, current: rootPrefix, remaining: remaining}
	if err := r.walk(); err != nil {
		return "", false, err
	}
	return r.finish()
}

type pathResolver struct {
	rootPrefix   string
	current      string
	remaining    []string
	hops         int
	missingDepth int
}

func (r *pathResolver) walk() error {
	for len(r.remaining) > 0 {
		if err := r.step(); err != nil {
			return err
		}
	}
	return nil
}

func (r *pathResolver) step() error {
	part := r.remaining[0]
	r.remaining = r.remaining[1:]

	if part == "" || part == "." {
		return nil
	}
	if part == ".." {
		if r.missingDepth > 0 {
			r.missingDepth--
		}
		r.current = popDir(r.current, r.rootPrefix)
		return nil
	}

	next := joinSegment(r.current, part)
	if r.missingDepth > 0 {
		r.current = next
		r.missingDepth++
		return nil
	}

	fi, err := os.Lstat(next)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.current = next
			r.missingDepth = 1
			return nil
		}
		return fmt.Errorf("lstat %q: %w", next, err)
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		return r.expandSymlink(next)
	}

	r.current = next
	return nil
}

func (r *pathResolver) expandSymlink(next string) error {
	r.hops++
	if r.hops > MaxSymlinkHops {
		return fmt.Errorf("%w: exceeded %d hops", ErrSymlinkLoop, MaxSymlinkHops)
	}
	target, err := os.Readlink(next)
	if err != nil {
		return fmt.Errorf("readlink %q: %w", next, err)
	}
	if filepath.IsAbs(target) {
		newRoot, targetParts := splitAbsRootAndParts(target)
		r.rootPrefix = newRoot
		r.current = newRoot
		r.remaining = prependParts(targetParts, r.remaining)
	} else {
		r.remaining = prependParts(splitPathParts(target), r.remaining)
	}
	return nil
}

func (r *pathResolver) finish() (string, bool, error) {
	if r.missingDepth == 0 {
		if _, err := os.Lstat(r.current); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return filepath.Clean(r.current), false, nil
			}
			return "", false, fmt.Errorf("lstat %q: %w", r.current, err)
		}
	}
	return filepath.Clean(r.current), r.missingDepth == 0, nil
}

func joinRaw(base, rel string) string {
	sep := string(filepath.Separator)
	if strings.HasSuffix(base, sep) {
		return base + rel
	}
	return base + sep + rel
}

func splitAbsRootAndParts(absPath string) (string, []string) {
	vol := filepath.VolumeName(absPath)
	rest := absPath[len(vol):]
	rootPrefix := vol + string(filepath.Separator)
	return rootPrefix, splitPathParts(rest)
}

func splitPathParts(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool {
		if runtime.GOOS == "windows" {
			return r == '/' || r == '\\'
		}
		return r == '/'
	})
}

func joinSegment(base, seg string) string {
	sep := string(filepath.Separator)
	if strings.HasSuffix(base, sep) {
		return base + seg
	}
	return base + sep + seg
}

func popDir(current, rootPrefix string) string {
	if current == rootPrefix {
		return rootPrefix
	}
	parent := filepath.Dir(current)
	if len(parent) < len(rootPrefix) {
		return rootPrefix
	}
	return parent
}

func prependParts(head, tail []string) []string {
	out := make([]string, 0, len(head)+len(tail))
	out = append(out, head...)
	out = append(out, tail...)
	return out
}
