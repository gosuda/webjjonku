package hub

import (
	"fmt"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/workspace"
)

// savedMountPrefix starts the ID of a folder that is open because of the settings, and
// not because of a terminal or a window.
const savedMountPrefix = "static:"

// IsSavedMount reports whether the Hub opened a folder by itself.
func IsSavedMount(m workspace.Mount) bool { return strings.HasPrefix(m.ID, savedMountPrefix) }

// applySettings saves a change of settings, and opens or closes the saved folders that it
// adds or removes. New folders open first, so that nothing changes if one cannot open. The
// folders of the start command stay open. An entry closes the folder that it opened, also
// if it is a link that leads to another folder now.
func (h *Hub) applySettings(change func(*config.Config) error) error {
	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()

	before, err := config.Load(h.configDir)
	if err != nil {
		return err
	}
	after := *before
	if err := change(&after); err != nil {
		return err
	}
	was, now := h.targetsOf(before.Roots), h.targetsOf(after.Roots)
	added, removed := without(now, was), without(was, now)
	main := h.runtime.ActiveRoot()
	var opened []workspace.Mount
	takeBack := func() { // no terminal has seen these folders
		for _, mt := range opened {
			h.detach(mt)
		}
	}
	for _, root := range added {
		if len(h.openMounts(root)) > 0 {
			continue // a second entry would show the folder to the apps twice
		}
		mt, err := h.runtime.AttachMount(h.ctx, workspace.Mount{ID: savedMountPrefix + root, Root: root})
		if err != nil {
			takeBack()
			return fmt.Errorf("open folder %q: %w", root, err)
		}
		opened = append(opened, mt)
	}
	if _, err := h.runtime.UpdateSaved(change); err != nil {
		takeBack()
		return err
	}
	for _, mt := range opened {
		h.broadcastMountLifecycle("attach", "attached", mt)
	}
	h.targets = make(map[string]string, len(now))
	for i, entry := range after.Roots {
		h.targets[entry] = now[i]
	}
	h.keepFolders(added, removed)
	for _, root := range without(removed, h.runRoots) {
		h.closeFolders(slices.DeleteFunc(h.openMounts(root), func(m workspace.Mount) bool { return !IsSavedMount(m) }))
	}
	if next := mainFolder(&after); next != "" && (h.runtime.ActiveRoot() != main || movesMain(before, &after, main)) {
		h.selectMainFolder(next)
	}
	return nil
}

func (h *Hub) targetsOf(entries []string) []string {
	out := make([]string, len(entries))
	for i, entry := range entries {
		target, known := h.targets[entry]
		if !known {
			target = settings.Target(entry)
		}
		out[i] = target
	}
	return out
}

// movesMain reports whether a save changes the main folder of the running Hub, which now
// is main and which the save did not close. Chats without a folder of their own work there,
// so it moves only if a person chose another one, or if the Hub used the setting so far.
func movesMain(before, after *config.Config, main string) bool {
	if after.ActiveRoot == before.ActiveRoot {
		return false
	}
	if after.ActiveRoot != "" && settings.Inside(before.Roots, after.ActiveRoot) {
		return true
	}
	was := mainFolder(before)
	return was != "" && settings.SameFolder(was, main) && settings.Inside(after.Roots, was)
}

// mainFolder is the saved main folder, or the first saved folder if there is none.
func mainFolder(cfg *config.Config) string {
	if cfg.ActiveRoot == "" && len(cfg.Roots) > 0 {
		return cfg.Roots[0]
	}
	return cfg.ActiveRoot
}

// keepFolders records which folders a person puts on the list, or takes off it, during this
// run. A new one must not close with a terminal, so a Hub that stops after its last terminal
// stays too.
func (h *Hub) keepFolders(added, removed []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kept = append(without(h.kept, removed), added...)
	if len(added) == 0 {
		return
	}
	h.keepHub = true
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
}

// without returns the folders of list that are not in other.
func without(list, other []string) []string {
	var out []string
	for _, root := range list {
		if !containsFolder(other, root) {
			out = append(out, root)
		}
	}
	return out
}

func containsFolder(list []string, folder string) bool {
	for _, root := range list {
		if settings.SameTarget(root, folder) {
			return true
		}
	}
	return false
}

func (h *Hub) openMounts(target string) []workspace.Mount {
	return slices.DeleteFunc(h.runtime.Workspace().Mounts(), func(m workspace.Mount) bool { return !settings.SameTarget(m.Target, target) })
}

// closeTerminalFolder closes the folder of a terminal that ended. A folder that was saved
// during this run stays open in the same entry, because its chats must not move to another
// folder. One that the start command left out closes.
func (h *Hub) closeTerminalFolder(mt workspace.Mount) {
	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()
	h.mu.Lock()
	kept := containsFolder(h.kept, mt.Target)
	h.mu.Unlock()
	if kept && len(h.openMounts(mt.Target)) == 1 &&
		h.runtime.Workspace().RenameMount(mt.ID, savedMountPrefix+mt.Root) == nil {
		return
	}
	h.closeFolders([]workspace.Mount{mt})
}

func (h *Hub) closeFolders(mounts []workspace.Mount) {
	for _, mt := range mounts {
		h.detach(mt)
		h.broadcastMountLifecycle("detach", "detached", mt)
	}
}

func (h *Hub) detach(mt workspace.Mount) {
	if err := h.runtime.DetachMount(h.ctx, mt.ID); err != nil {
		h.logger.Warn().Err(err).Msg("failed to detach workspace mount")
	}
}

// selectMainFolder leaves the main folder alone if this run does not have the new one open.
func (h *Hub) selectMainFolder(main string) {
	if !slices.ContainsFunc(h.runtime.Workspace().Mounts(), func(m workspace.Mount) bool { return settings.Inside([]string{m.Root}, main) }) {
		return
	}
	info, err := h.runtime.Workspace().SetActiveRoot(h.ctx, main, false)
	if err != nil {
		h.logger.Warn().Err(err).Msg("failed to select the main folder")
		return
	}
	h.runtime.OnWorkspaceSwitch(h.ctx, info.Path)
}
