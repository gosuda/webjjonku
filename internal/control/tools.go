package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/doctor"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/sharedfile"
)

const maxDirs = 500

// Doctor implements controlapi.API.
func (s *Service) Doctor(ctx context.Context, name string) (api.Doctor, error) {
	p, err := s.profile(name)
	if err != nil {
		return api.Doctor{}, err
	}
	r := doctor.Collect(ctx, p.name, "gui", p.dir)
	hubCheck := check("hub", r.HubErr, false, "")
	if errors.Is(r.HubErr, hub.ErrHubOffline) {
		hubCheck = api.Check{Name: "hub", Optional: true} // a stopped Hub is no problem
	}
	checks := []api.Check{
		check("config", r.ConfigErr, false, p.dir),
		check("git", r.GitErr, false, ""),
		hubCheck,
		check("failures", r.FailureErr, false, strconv.Itoa(r.FailureCount)),
		check("ripgrep", r.RipgrepErr, true, ""),
	}
	if r.Provider == config.TunnelProviderPortal {
		checks = append(checks,
			api.Check{Name: "portal_program", OK: r.PortalVersion != "", Optional: true, Detail: r.PortalVersion},
			api.Check{Name: "portal_identity", OK: true, Detail: r.IdentityMode})
	}
	servers := make([]string, 0, len(r.LanguageServers))
	for server := range r.LanguageServers {
		servers = append(servers, server)
	}
	slices.Sort(servers)
	for _, server := range servers {
		checks = append(checks, api.Check{Name: server, OK: r.LanguageServers[server], Optional: true})
	}
	healthy := !slices.ContainsFunc(checks, func(c api.Check) bool { return !c.OK && !c.Optional })
	return api.Doctor{Healthy: healthy, Checks: checks}, nil
}

func check(name string, err error, optional bool, detail string) api.Check {
	if err != nil {
		detail = err.Error()
	}
	return api.Check{Name: name, OK: err == nil, Optional: optional, Detail: detail}
}

// Failures implements controlapi.API.
func (s *Service) Failures(_ context.Context, name, class string) ([]api.Failure, error) {
	p, err := s.profile(name)
	if err != nil {
		return nil, err
	}
	if class != "" && !failure.ValidClass(failure.Class(class)) {
		return nil, fail(api.CodeInvalidValue, "unknown kind of problem %q", class)
	}
	records, err := failure.LoadRecords(p.dir, failure.MaxListLimit, failure.Class(class))
	if err != nil {
		return nil, internal(err)
	}
	out := make([]api.Failure, len(records))
	for i := range records {
		r := &records[i]
		out[i] = api.Failure{
			ID: r.ID, Time: r.Time, Class: string(r.Class), Component: r.Component, Tool: r.Tool,
			CallID: r.CallID, ChatID: r.ChatID, Version: r.Version, System: r.OS + "/" + r.Arch,
			Fingerprint: r.Fingerprint, Message: r.Error, Detail: r.Detail, Args: r.Args,
		}
		for _, f := range r.Stack {
			out[i].Stack = append(out[i].Stack, fmt.Sprintf("%s (%s:%d)", f.Function, f.File, f.Line))
		}
	}
	return out, nil
}

// CreateProfile implements controlapi.API. The new profile gets a port of its own, so
// that it can run beside the others.
func (s *Service) CreateProfile(ctx context.Context, name string, restricted bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fail(api.CodeProfileName, "the name is empty")
	}
	return s.run(ctx, name, func(_ context.Context, p *profile) error {
		if _, err := os.Stat(p.dir); err == nil || p.name == hub.DefaultProfile {
			return fail(api.CodeProfileExists, "%q", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		port, err := s.freePort(config.DefaultPort + 1)
		if err != nil {
			return err
		}
		cfg := config.Default()
		cfg.Port = port
		if restricted {
			cfg.AllowWrite, cfg.AllowShell, cfg.Git.AllowPush = false, false, false
		}
		return config.SaveAtomic(p.dir, cfg)
	})
}

// panelFile holds the choices of the control panel itself, beside the default profile.
const panelFile = "gui.json"

type panelChoices struct {
	Language string `json:"language,omitempty"`
	// AutoStart says for a profile if its Hub starts with the program. A profile that is
	// not in it gets the answer from its first saved folder.
	AutoStart map[string]bool `json:"autoStart,omitempty"`
}

func (s *Service) choices() panelChoices {
	var c panelChoices
	base, err := hub.ResolveConfigDir(s.opts.BaseConfigDir, hub.DefaultProfile)
	if err != nil {
		return c
	}
	if data, err := sharedfile.Read(filepath.Join(base, panelFile)); err == nil {
		_ = json.Unmarshal(data, &c) // a damaged file only loses the choices
	}
	return c
}

func (s *Service) choose(change func(*panelChoices)) error {
	s.panel.Lock()
	defer s.panel.Unlock()
	base, err := hub.ResolveConfigDir(s.opts.BaseConfigDir, hub.DefaultProfile)
	if err != nil {
		return internal(err)
	}
	c := s.choices()
	change(&c)
	data, err := json.Marshal(c)
	if err != nil {
		return internal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return internal(err)
	}
	return internal(sharedfile.Write(filepath.Join(base, panelFile), data))
}

// SetLanguage implements controlapi.API.
func (s *Service) SetLanguage(_ context.Context, lang string) error {
	if lang != "en" && lang != "ko" {
		return fail(api.CodeInvalidValue, "unknown language %q", lang)
	}
	return s.choose(func(c *panelChoices) { c.Language = lang })
}

// ListDirs implements controlapi.API.
func (s *Service) ListDirs(_ context.Context, path string) (api.DirList, error) {
	if path = settings.Trim(path); path == "" {
		if runtime.GOOS == "windows" {
			return drives(), nil
		}
		path = "/"
	}
	if !filepath.IsAbs(path) {
		return api.DirList{}, fail(api.CodeFolderMissing, "%q is not a full path", path)
	}
	path = filepath.Clean(path)
	entries, err := os.ReadDir(path)
	if err != nil {
		return api.DirList{}, fail(api.CodeFolderMissing, "%v", err)
	}
	// Folders of programs, such as .cache, come after the folders of the person.
	slices.SortStableFunc(entries, func(a, b os.DirEntry) int { return hidden(a) - hidden(b) })
	out := api.DirList{Path: path, Dirs: []api.DirEntry{}}
	if parent := filepath.Dir(path); parent != path {
		out.Parent = parent
	}
	for _, e := range entries {
		full := filepath.Join(path, e.Name())
		if !e.IsDir() {
			if e.Type()&(os.ModeSymlink|os.ModeIrregular) == 0 { // a junction of Windows is irregular
				continue
			}
			if info, err := os.Stat(full); err != nil || !info.IsDir() {
				continue
			}
		}
		if len(out.Dirs) == maxDirs {
			out.Truncated = true
			break
		}
		out.Dirs = append(out.Dirs, api.DirEntry{Name: e.Name(), Path: full})
	}
	return out, nil
}

func hidden(e os.DirEntry) int {
	if strings.HasPrefix(e.Name(), ".") {
		return 1
	}
	return 0
}

func drives() api.DirList {
	out := api.DirList{Dirs: []api.DirEntry{}}
	for letter := 'A'; letter <= 'Z'; letter++ {
		root := string(letter) + `:\`
		if _, err := os.Stat(root); err == nil {
			out.Dirs = append(out.Dirs, api.DirEntry{Name: root, Path: root})
		}
	}
	return out
}
