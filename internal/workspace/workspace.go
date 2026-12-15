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

type managerConfig struct {
	configDir       string
	worktreeCreator WorktreeCreator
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
	return func(cfg *managerConfig) {
		cfg.worktreeCreator = fn
	}
}

type pendingChatRoot struct {
	path      string
	wasActive bool
}

type chatRootState struct {
	chatID      string
	activeRoot  string
	pendingRoot *pendingChatRoot
	changed     bool
	elem        *list.Element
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
	worktreeCreator WorktreeCreator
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
		worktreeCreator: cfg.worktreeCreator,
	}

	for _, rawRoot := range roots {
		canon, err := m.validateExistingDir(rawRoot)
		if err != nil {
			return nil, fmt.Errorf("validate root %q: %w", rawRoot, err)
		}
		if !m.hasRootLocked(canon) {
			m.roots = append(m.roots, canon)
			m.mounts = append(m.mounts, &Mount{
				ID:    "static:" + canon,
				Alias: m.uniqueAliasLocked(filepath.Base(canon)),
				Root:  canon,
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

// ActiveRoot returns the canonical default active workspace root, or empty if unbound.
func (m *Manager) ActiveRoot() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeRoot
}

// ActiveRootFor returns the canonical active workspace root for chatID, falling
// back to the default active root when chatID has no valid per-chat override.
func (m *Manager) ActiveRootFor(chatID string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeRootForLocked(chatID)
}

func (m *Manager) activeRootForLocked(chatID string) string {
	if !chatctx.IsExplicitID(chatID) {
		return m.activeRoot
	}
	if st, ok := m.sessions[chatID]; ok && st.activeRoot != "" {
		if _, _, allowed := m.matchAllowedRootLocked(st.activeRoot); allowed {
			return st.activeRoot
		}
	}
	return m.activeRoot
}

func (m *Manager) RefreshCachedChatRoot(chatID string) bool {
	m.mu.Lock()
	st := m.sessions[chatID]
	if st == nil {
		m.mu.Unlock()
		return false
	}
	m.sessionOrder.MoveToFront(st.elem)
	pending := st.pendingRoot
	if pending == nil {
		m.mu.Unlock()
		return true
	}
	_, _, mounted := m.matchAllowedRootLocked(pending.path)
	m.mu.Unlock()
	if mounted {
		m.resumeChatRoot(chatID, pending)
	}
	return true
}

func (m *Manager) resumeChatRoot(chatID string, pending *pendingChatRoot) {
	canon, err := m.validateExistingDir(pending.path)
	if err != nil || !samePath(canon, pending.path, m.env.goos) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.sessions[chatID]
	if m.closed || st == nil || st.pendingRoot != pending {
		return
	}
	if _, _, allowed := m.matchAllowedRootLocked(canon); !allowed {
		return
	}
	if pending.wasActive && !samePath(m.activeRoot, canon, m.env.goos) {
		st.changed = true
	}
	st.activeRoot, st.pendingRoot = canon, nil
}

func (m *Manager) RestoreActiveRootFor(chatID, targetPath string) bool {
	if !chatctx.IsExplicitID(chatID) {
		return false
	}
	var canon string
	if targetPath != "" {
		var err error
		canon, err = m.validateExistingDir(targetPath)
		if err != nil {
			return false
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	st := m.touchChatLocked(chatID)
	if canon == "" || st.pendingRoot != nil {
		return false
	}
	_, _, allowed := m.matchAllowedRootLocked(canon)
	if st.activeRoot != "" {
		return allowed
	}
	if !allowed {
		st.pendingRoot = &pendingChatRoot{path: canon}
		return false
	}
	st.activeRoot = canon
	return true
}

func (m *Manager) touchChatLocked(chatID string) *chatRootState {
	if m.sessions == nil {
		m.sessions = make(map[string]*chatRootState)
	}
	if m.sessionOrder == nil {
		m.sessionOrder = list.New()
	}
	if st, ok := m.sessions[chatID]; ok {
		m.sessionOrder.MoveToFront(st.elem)
		return st
	}
	st := &chatRootState{chatID: chatID}
	st.elem = m.sessionOrder.PushFront(st)
	m.sessions[chatID] = st
	for len(m.sessions) > MaxChatSessions {
		back := m.sessionOrder.Back()
		if back == nil {
			break
		}
		old := back.Value.(*chatRootState)
		m.sessionOrder.Remove(back)
		delete(m.sessions, old.chatID)
	}
	return st
}

func (m *Manager) switchChatRootLocked(chatID, root string) {
	st := m.touchChatLocked(chatID)
	if !samePath(m.activeRootForLocked(chatID), root, m.env.goos) {
		st.changed = true
	}
	st.activeRoot, st.pendingRoot = root, nil
}

func (m *Manager) pruneInvalidSessionRootsLocked() {
	for _, st := range m.sessions {
		if st.activeRoot == "" {
			continue
		}
		if _, _, ok := m.matchAllowedRootLocked(st.activeRoot); !ok {
			st.pendingRoot = &pendingChatRoot{path: st.activeRoot, wasActive: true}
			st.activeRoot = ""
			st.changed = true
		}
	}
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
			ID:    "static:" + canon,
			Alias: m.uniqueAliasLocked(filepath.Base(canon)),
			Root:  canon,
		})
	}
	return canon, nil
}

// AttachMount validates and attaches a live workspace directory along with its
// captured in-memory shell environment snapshot. Multiple concurrent mounts are
// assigned unique short aliases for stateless multi-directory access.
func (m *Manager) AttachMount(in Mount) (Mount, error) {
	canon, err := m.validateExistingDir(in.Root)
	if err != nil {
		return Mount{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Mount{}, ErrClosed
	}

	id := strings.TrimSpace(in.ID)
	var oldRoot string
	if id == "" {
		m.mountSeq = max(m.mountSeq, uint64(len(m.mounts)))
		for {
			m.mountSeq++
			id = fmt.Sprintf("mount-%d", m.mountSeq)
			if m.findMountIndexLocked(id) < 0 {
				break
			}
		}
	} else if idx := m.findMountIndexLocked(id); idx >= 0 {
		oldRoot = m.removeMountLocked(idx)
	}

	aliasBase := sanitizeMountAlias(in.Alias)
	if aliasBase == "" {
		aliasBase = sanitizeMountAlias(filepath.Base(canon))
	}
	if aliasBase == "" {
		aliasBase = "workspace"
	}
	alias := m.uniqueAliasLocked(aliasBase)

	var envCopy []string
	if len(in.Env) > 0 {
		envCopy = make([]string, len(in.Env))
		copy(envCopy, in.Env)
	}
	mt := &Mount{
		ID:       id,
		Alias:    alias,
		Root:     canon,
		Env:      envCopy,
		GitName:  strings.TrimSpace(in.GitName),
		GitEmail: strings.TrimSpace(in.GitEmail),
	}
	m.mounts = append(m.mounts, mt)
	if !m.hasRootLocked(canon) {
		m.roots = append(m.roots, canon)
	}
	if m.activeRoot == "" {
		m.activeRoot = canon
		m.workspaceChanged = true
	}

	var closeErr error
	if oldRoot != "" {
		closeErr = m.releaseMountRootLocked(oldRoot)
	}
	return Mount{
		ID:       mt.ID,
		Alias:    mt.Alias,
		Root:     mt.Root,
		GitName:  mt.GitName,
		GitEmail: mt.GitEmail,
	}, closeErr
}

// DetachMount removes an attached mount by ID, wipes its in-memory shell environment,
// and closes any *os.Root handle no longer referenced by remaining mounts.
func (m *Manager) DetachMount(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}

	idx := m.findMountIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("mount %q: %w", id, ErrRootNotFound)
	}
	root := m.removeMountLocked(idx)
	return m.releaseMountRootLocked(root)
}

func (m *Manager) findMountIndexLocked(id string) int {
	for i, mt := range m.mounts {
		if mt.ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) removeMountLocked(idx int) string {
	removed := m.mounts[idx]
	clear(removed.Env)
	m.mounts = slices.Delete(m.mounts, idx, idx+1)
	return removed.Root
}

func (m *Manager) releaseMountRootLocked(root string) error {
	for _, mt := range m.mounts {
		if samePath(mt.Root, root, m.env.goos) {
			return nil
		}
	}
	if idx := m.findRootIndexLocked(root); idx >= 0 {
		return m.removeRootLocked(idx)
	}
	return nil
}

// UpdateMountEnv replaces the in-memory shell environment snapshot for mount id.
func (m *Manager) UpdateMountEnv(id string, env []string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, mt := range m.mounts {
		if mt.ID == id {
			clear(mt.Env)
			if len(env) > 0 {
				mt.Env = make([]string, len(env))
				copy(mt.Env, env)
			} else {
				mt.Env = nil
			}
			return true
		}
	}
	return false
}

// Mounts returns a safe snapshot copy of all registered workspace mounts (excluding raw Env).
func (m *Manager) Mounts() []Mount {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Mount, 0, len(m.mounts))
	for _, mt := range m.mounts {
		out = append(out, Mount{
			ID:       mt.ID,
			Alias:    mt.Alias,
			Root:     mt.Root,
			GitName:  mt.GitName,
			GitEmail: mt.GitEmail,
		})
	}
	return out
}

// EnvForPath returns a copy of the captured shell environment for the most-specific
// attached mount covering absOrRoot, or nil if that mount uses the default process environment.
func (m *Manager) EnvForPath(absOrRoot string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	target := filepath.Clean(strings.TrimSpace(absOrRoot))
	if target == "" {
		target = m.activeRoot
	}
	if target == "" {
		return nil
	}
	var best *Mount
	bestLen := -1
	caseInsensitive := isCaseInsensitiveOS(m.env.goos)
	for _, mt := range m.mounts {
		if len(mt.Env) == 0 {
			continue
		}
		if _, ok := withinRoot(mt.Root, target, caseInsensitive); ok && len(mt.Root) > bestLen {
			best = mt
			bestLen = len(mt.Root)
		}
	}
	if best == nil {
		return nil
	}
	out := make([]string, len(best.Env))
	copy(out, best.Env)
	return out
}

// RootForWorkspace resolves a mount alias or allowed canonical path to its root path.
func (m *Manager) RootForWorkspace(workspaceRef string) (string, error) {
	return m.RootForWorkspaceHint(workspaceRef, "")
}

// RootForWorkspaceHint behaves like RootForWorkspace and enriches ErrRootNotFound
// with available mount aliases and a nested-subdirectory/git-repo parameter hint
// (subParam such as "path" or "workdir") when workspaceRef matches a subdirectory
// under the active workspace root.
func (m *Manager) RootForWorkspaceHint(workspaceRef, subParam string) (string, error) {
	return m.RootForWorkspaceHintFor(chatctx.DefaultID, workspaceRef, subParam)
}

// RootForWorkspaceHintFor resolves workspaceRef using chatID's active workspace root.
func (m *Manager) RootForWorkspaceHintFor(chatID, workspaceRef, subParam string) (string, error) {
	ref := strings.TrimSpace(workspaceRef)
	if ref == "" {
		active := m.ActiveRootFor(chatID)
		if active == "" {
			return "", ErrNoActiveRoot
		}
		return active, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return "", ErrClosed
	}
	for _, mt := range m.mounts {
		if mt.Alias == ref {
			return mt.Root, nil
		}
	}
	for _, mt := range m.mounts {
		if strings.EqualFold(mt.Alias, ref) {
			return mt.Root, nil
		}
	}
	cleaned := filepath.Clean(ref)
	for _, r := range m.roots {
		if r == cleaned {
			return r, nil
		}
	}

	aliases := make([]string, 0, len(m.mounts))
	for _, mt := range m.mounts {
		if mt.Alias != "" {
			aliases = append(aliases, mt.Alias)
		}
	}

	var hints []string
	if len(aliases) > 0 {
		hints = append(hints, fmt.Sprintf("available workspaces: %s", strings.Join(aliases, ", ")))
	}
	activeRoot := m.activeRootForLocked(chatID)
	if activeRoot != "" && !filepath.IsAbs(ref) && !strings.Contains(ref, "..") {
		cand := filepath.Clean(filepath.Join(activeRoot, ref))
		if _, ok := withinRoot(activeRoot, cand, isCaseInsensitiveOS(m.env.goos)); ok {
			if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
				kind := "subdirectory"
				if _, gitErr := os.Stat(filepath.Join(cand, ".git")); gitErr == nil {
					kind = "nested git repository"
				}
				paramHint := fmt.Sprintf("path=%q or workdir=%q", ref, ref)
				if strings.TrimSpace(subParam) != "" {
					paramHint = fmt.Sprintf("%s=%q", strings.TrimSpace(subParam), ref)
				}
				hints = append(hints, fmt.Sprintf("%q is a %s under active root; omit workspace and pass %s instead", ref, kind, paramHint))
			}
		}
	}
	if len(hints) > 0 {
		return "", fmt.Errorf("workspace %q: %w (%s)", workspaceRef, ErrRootNotFound, strings.Join(hints, "; "))
	}
	return "", fmt.Errorf("workspace %q: %w", workspaceRef, ErrRootNotFound)
}

// ResolvePathInWorkspace resolves relOrAbs relative to workspaceRef (a mount alias or root path)
// without mutating global activeRoot. If workspaceRef is empty, it delegates to ResolvePath.
func (m *Manager) ResolvePathInWorkspace(workspaceRef, relOrAbs string) (ResolvedPath, error) {
	return m.ResolvePathInWorkspaceFor(chatctx.DefaultID, workspaceRef, relOrAbs)
}

// ResolvePathInWorkspaceFor resolves relOrAbs relative to workspaceRef using chatID's active root.
func (m *Manager) ResolvePathInWorkspaceFor(chatID, workspaceRef, relOrAbs string) (ResolvedPath, error) {
	if strings.TrimSpace(workspaceRef) == "" {
		return m.ResolvePathFor(chatID, relOrAbs)
	}
	baseRoot, err := m.RootForWorkspaceHintFor(chatID, workspaceRef, "")
	if err != nil {
		return ResolvedPath{}, err
	}
	if strings.TrimSpace(relOrAbs) == "" || strings.TrimSpace(relOrAbs) == "." {
		return m.ResolvePathFor(chatID, baseRoot)
	}
	if filepath.IsAbs(relOrAbs) {
		return m.ResolvePathFor(chatID, relOrAbs)
	}
	return m.resolveRelativeToFor(chatID, baseRoot, relOrAbs)
}

func (m *Manager) uniqueAliasLocked(base string) string {
	used := make(map[string]struct{}, len(m.mounts))
	for _, mt := range m.mounts {
		used[strings.ToLower(mt.Alias)] = struct{}{}
	}
	if _, exists := used[strings.ToLower(base)]; !exists {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, exists := used[strings.ToLower(cand)]; !exists {
			return cand
		}
	}
}

func sanitizeMountAlias(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." || s == ".." || s == string(filepath.Separator) {
		return ""
	}
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, `\`, "-")
	return strings.Trim(s, "- ")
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
	if canon, _, err := resolvePathWithHops(dir, MaxSymlinkHops); err == nil {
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

// SetActiveRoot switches the default active workspace root to targetPath, which must be
// an allowed root or a subdirectory inside one. When createWorktree is true, the
// configured WorktreeCreator is invoked outside the manager lock and the created
// worktree directory is registered and bound as the active root.
func (m *Manager) SetActiveRoot(ctx context.Context, targetPath string, createWorktree bool) (RootInfo, error) {
	return m.SetActiveRootFor(ctx, chatctx.DefaultID, targetPath, createWorktree)
}

// SetActiveRootFor switches the active workspace root strictly for chatID (without
// affecting other chats or the default root when chatID is explicit).
func (m *Manager) SetActiveRootFor(ctx context.Context, chatID, targetPath string, createWorktree bool) (RootInfo, error) {
	if err := ctx.Err(); err != nil {
		return RootInfo{}, err
	}
	if err := checkBasicPath(targetPath); err != nil {
		return RootInfo{}, err
	}

	explicit := chatctx.IsExplicitID(chatID)

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return RootInfo{}, ErrClosed
	}
	curActive := m.activeRootForLocked(chatID)
	creator := m.worktreeCreator
	m.mu.RUnlock()

	candidate := targetPath
	if !filepath.IsAbs(candidate) && curActive != "" {
		candidate = filepath.Join(curActive, candidate)
	}

	canon, err := m.validateExistingDir(candidate)
	if err != nil {
		return RootInfo{}, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return RootInfo{}, ErrClosed
	}
	_, _, allowed := m.matchAllowedRootLocked(canon)
	m.mu.RUnlock()
	if !allowed {
		return RootInfo{}, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
	}

	if !createWorktree {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed {
			return RootInfo{}, ErrClosed
		}
		if _, _, stillAllowed := m.matchAllowedRootLocked(canon); !stillAllowed {
			return RootInfo{}, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
		}
		if explicit {
			m.switchChatRootLocked(chatID, canon)
		} else if !samePath(m.activeRoot, canon, m.env.goos) {
			m.activeRoot = canon
			m.workspaceChanged = true
		}
		return RootInfo{Path: canon, Worktree: false}, nil
	}

	if creator == nil {
		return RootInfo{}, errors.New("worktree creation is not configured")
	}

	wtRaw, err := creator(ctx, canon)
	if err != nil {
		return RootInfo{}, fmt.Errorf("create worktree for %q: %w", canon, err)
	}
	wtCanon, err := m.validateExistingDir(wtRaw)
	if err != nil {
		return RootInfo{}, fmt.Errorf("validate worktree %q: %w", wtRaw, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return RootInfo{}, ErrClosed
	}
	if !m.hasRootLocked(wtCanon) {
		m.roots = append(m.roots, wtCanon)
	}
	if explicit {
		m.switchChatRootLocked(chatID, wtCanon)
	} else if !samePath(m.activeRoot, wtCanon, m.env.goos) {
		m.activeRoot = wtCanon
		m.workspaceChanged = true
	}
	return RootInfo{Path: wtCanon, Worktree: true}, nil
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

// WorkspaceChanged reports whether the default active workspace root has changed since the last ack.
func (m *Manager) WorkspaceChanged() bool {
	return m.WorkspaceChangedFor(chatctx.DefaultID)
}

// WorkspaceChangedFor reports whether chatID's active workspace root has changed since the last ack.
func (m *Manager) WorkspaceChangedFor(chatID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if chatctx.IsExplicitID(chatID) {
		if st, ok := m.sessions[chatID]; ok {
			return st.changed
		}
		return false
	}
	return m.workspaceChanged
}

// AckWorkspaceChanged clears the default workspace-changed indicator.
func (m *Manager) AckWorkspaceChanged() {
	m.AckWorkspaceChangedFor(chatctx.DefaultID)
}

// AckWorkspaceChangedFor clears chatID's workspace-changed indicator.
func (m *Manager) AckWorkspaceChangedFor(chatID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if chatctx.IsExplicitID(chatID) {
		if st, ok := m.sessions[chatID]; ok {
			st.changed = false
		}
		return
	}
	m.workspaceChanged = false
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
	canonical, exists, err := resolvePathWithHops(rawCandidate, MaxSymlinkHops)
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

	for i, seg := range segs {
		lower := strings.ToLower(seg)
		if colon := strings.IndexByte(lower, ':'); colon >= 0 {
			if normalizeGitSegment(lower[:colon]) == ".git" {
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
	canon, exists, err := resolvePathWithHops(raw, MaxSymlinkHops)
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

// resolvePathWithHops walks rawPath component-by-component, expanding symlinks
// (including dangling symlinks and symlinked ancestors of missing leaves) up to
// maxHops total expansions.
func resolvePathWithHops(rawPath string, maxHops int) (string, bool, error) {
	fullRaw := rawPath
	if !filepath.IsAbs(fullRaw) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false, fmt.Errorf("getwd: %w", err)
		}
		fullRaw = joinRaw(cwd, fullRaw)
	}

	rootPrefix, remaining := splitAbsRootAndParts(fullRaw)
	current := rootPrefix
	hops := 0
	missingDepth := 0

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]

		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if missingDepth > 0 {
				missingDepth--
			}
			current = popDir(current, rootPrefix)
			continue
		}

		next := joinSegment(current, part)
		if missingDepth > 0 {
			current = next
			missingDepth++
			continue
		}

		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				current = next
				missingDepth = 1
				continue
			}
			return "", false, fmt.Errorf("lstat %q: %w", next, err)
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxHops {
				return "", false, fmt.Errorf("%w: exceeded %d hops", ErrSymlinkLoop, maxHops)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", false, fmt.Errorf("readlink %q: %w", next, err)
			}
			if filepath.IsAbs(target) {
				newRoot, targetParts := splitAbsRootAndParts(target)
				rootPrefix = newRoot
				current = newRoot
				remaining = prependParts(targetParts, remaining)
			} else {
				targetParts := splitPathParts(target)
				remaining = prependParts(targetParts, remaining)
			}
			continue
		}

		current = next
	}

	if missingDepth == 0 {
		if _, err := os.Lstat(current); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return filepath.Clean(current), false, nil
			}
			return "", false, fmt.Errorf("lstat %q: %w", current, err)
		}
	}

	return filepath.Clean(current), missingDepth == 0, nil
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
