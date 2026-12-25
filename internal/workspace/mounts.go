package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/settings"
)

// MountChange records the default root on either side of a single mount mutation.
// Equal roots mean no switch. A close error does not undo a committed change.
type MountChange struct{ Before, After string }

// AttachMount validates and attaches a live workspace directory along with its
// captured in-memory shell environment snapshot. Multiple concurrent mounts are
// assigned unique short aliases for stateless multi-directory access.
func (m *Manager) AttachMount(in Mount) (Mount, error) {
	attached, _, err := m.AttachMountWithChange(in)
	return attached, err
}

// AttachMountWithChange reports the default-root transition made by this attachment.
func (m *Manager) AttachMountWithChange(in Mount) (Mount, MountChange, error) {
	return m.attachMount(in, m.validateExistingDir)
}

func (m *Manager) attachMount(in Mount, validate func(string) (string, error)) (Mount, MountChange, error) {
	canon, err := validate(in.Root)
	if err != nil {
		return Mount{}, MountChange{}, err
	}
	target := settings.Target(canon)
	aliasBase := sanitizeMountAlias(in.Alias)
	if aliasBase == "" {
		aliasBase = sanitizeMountAlias(filepath.Base(canon))
	}
	if aliasBase == "" {
		aliasBase = "workspace"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Mount{}, MountChange{}, ErrClosed
	}

	before := m.activeRoot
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
		Target:   target,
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
		Target:   mt.Target,
	}, MountChange{Before: before, After: m.activeRoot}, closeErr
}

// DetachMount removes an attached mount by ID, wipes its in-memory shell environment,
// and closes any *os.Root handle no longer referenced by remaining mounts.
func (m *Manager) DetachMount(id string) error {
	_, err := m.DetachMountWithChange(id)
	return err
}

// DetachMountWithChange reports the default-root transition made by this detachment.
func (m *Manager) DetachMountWithChange(id string) (MountChange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return MountChange{}, ErrClosed
	}

	idx := m.findMountIndexLocked(id)
	if idx < 0 {
		return MountChange{}, fmt.Errorf("mount %q: %w", id, ErrRootNotFound)
	}
	before := m.activeRoot
	root := m.removeMountLocked(idx)
	err := m.releaseMountRootLocked(root)
	return MountChange{Before: before, After: m.activeRoot}, err
}

// RenameMount gives a mount another ID and wipes what it got from its terminal. The mount
// stays open all the time, so that no chat loses its folder.
func (m *Manager) RenameMount(id, newID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.findMountIndexLocked(id)
	if idx < 0 || m.findMountIndexLocked(newID) >= 0 {
		return fmt.Errorf("mount %q: %w", id, ErrRootNotFound)
	}
	mt := m.mounts[idx]
	clear(mt.Env)
	mt.ID, mt.Env, mt.GitName, mt.GitEmail = newID, nil, "", ""
	return nil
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
			Target:   mt.Target,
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
	if mt := m.mountForAliasLocked(ref); mt != nil {
		return mt.Root, nil
	}
	if idx := slices.Index(m.roots, filepath.Clean(ref)); idx >= 0 {
		return m.roots[idx], nil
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
	if hint := m.workspaceSubdirHintLocked(chatID, ref, subParam); hint != "" {
		hints = append(hints, hint)
	}
	if len(hints) > 0 {
		return "", fmt.Errorf("workspace %q: %w (%s)", workspaceRef, ErrRootNotFound, strings.Join(hints, "; "))
	}
	return "", fmt.Errorf("workspace %q: %w", workspaceRef, ErrRootNotFound)
}

func (m *Manager) mountForAliasLocked(ref string) *Mount {
	var folded *Mount
	for _, mt := range m.mounts {
		if mt.Alias == ref {
			return mt
		}
		if folded == nil && strings.EqualFold(mt.Alias, ref) {
			folded = mt
		}
	}
	return folded
}

func (m *Manager) workspaceSubdirHintLocked(chatID, ref, subParam string) string {
	activeRoot := m.activeRootForLocked(chatID)
	if activeRoot == "" || filepath.IsAbs(ref) || strings.Contains(ref, "..") {
		return ""
	}
	cand := filepath.Join(activeRoot, ref)
	if _, ok := withinRoot(activeRoot, cand, isCaseInsensitiveOS(m.env.goos)); !ok {
		return ""
	}
	if info, err := os.Stat(cand); err != nil || !info.IsDir() {
		return ""
	}
	kind := "subdirectory"
	if _, err := os.Stat(filepath.Join(cand, ".git")); err == nil {
		kind = "nested git repository"
	}
	var paramHint string
	if param := strings.TrimSpace(subParam); param != "" {
		paramHint = fmt.Sprintf("%s=%q", param, ref)
	} else {
		paramHint = fmt.Sprintf("path=%q or workdir=%q", ref, ref)
	}
	return fmt.Sprintf("%q is a %s under active root; omit workspace and pass %s instead", ref, kind, paramHint)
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
	if trimmed := strings.TrimSpace(relOrAbs); trimmed == "" || trimmed == "." {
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
