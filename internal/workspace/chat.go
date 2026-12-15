package workspace

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"gosuda.org/webjjonku/internal/chatctx"
)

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
	canon, creator, err := m.canonicalRoot(chatID, targetPath)
	if err != nil {
		return RootInfo{}, err
	}
	if createWorktree {
		canon, err = m.createWorktreeRoot(ctx, canon, creator)
		if err != nil {
			return RootInfo{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return RootInfo{}, ErrClosed
	}
	if createWorktree {
		if !m.hasRootLocked(canon) {
			m.roots = append(m.roots, canon)
		}
	} else if _, _, allowed := m.matchAllowedRootLocked(canon); !allowed {
		return RootInfo{}, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
	}
	if chatctx.IsExplicitID(chatID) {
		m.switchChatRootLocked(chatID, canon)
	} else if !samePath(m.activeRoot, canon, m.env.goos) {
		m.activeRoot = canon
		m.workspaceChanged = true
	}
	return RootInfo{Path: canon, Worktree: createWorktree}, nil
}

func (m *Manager) canonicalRoot(chatID, targetPath string) (string, WorktreeCreator, error) {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return "", nil, ErrClosed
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
		return "", nil, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return "", nil, ErrClosed
	}
	_, _, allowed := m.matchAllowedRootLocked(canon)
	m.mu.RUnlock()
	if !allowed {
		return "", nil, fmt.Errorf("%q: %w", canon, ErrOutsideWorkspace)
	}
	return canon, creator, nil
}

func (m *Manager) createWorktreeRoot(ctx context.Context, canon string, creator WorktreeCreator) (string, error) {
	if creator == nil {
		return "", errors.New("worktree creation is not configured")
	}
	wtRaw, err := creator(ctx, canon)
	if err != nil {
		return "", fmt.Errorf("create worktree for %q: %w", canon, err)
	}
	wtCanon, err := m.validateExistingDir(wtRaw)
	if err != nil {
		return "", fmt.Errorf("validate worktree %q: %w", wtRaw, err)
	}
	return wtCanon, nil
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
