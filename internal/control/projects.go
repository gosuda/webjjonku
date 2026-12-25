package control

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/security"
	"gosuda.org/webjjonku/internal/settings"
)

// emailAge is how long a Git email that was looked up counts as current.
const emailAge = time.Minute

type email struct {
	value string
	known bool
	asked time.Time
}

// listProfiles returns every profile with its folders. A Hub that does not answer counts
// as stopped, so that one profile cannot hide the others.
func (s *Service) listProfiles(ctx context.Context) ([]api.Profile, error) {
	names, err := s.profileNames()
	if err != nil {
		return nil, err
	}
	out := make([]api.Profile, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		p, err := s.profile(name)
		if err != nil {
			return nil, err
		}
		wg.Go(func() { out[i] = s.summary(ctx, p) })
	}
	wg.Wait()
	return out, nil
}

func (s *Service) summary(ctx context.Context, p *profile) api.Profile {
	out := api.Profile{Name: p.name}
	var st *hub.Status
	// Asking can disturb a Hub that starts now, so ask only when idle.
	if p.currentPhase() == "" {
		if live, err := p.live(ctx); err == nil && live != nil && live.Config != nil {
			st = live
		}
	}
	cfg, err := p.load()
	switch {
	case err == nil:
	case st != nil:
		cfg = st.Config
	default:
		out.Unreadable = true // Health explains a file that does not load
		return out
	}
	rights := cfg
	if st != nil {
		rights = st.Config
	}
	out.Running = st != nil
	out.Write, out.Shell, out.Push = rights.AllowWrite, rights.AllowShell, rights.Git.AllowPush
	out.Folders = s.folders(p, st, rights, cfg.Roots)
	return out
}

// folders lists what is open in a running Hub, and then the saved folders that are not.
func (s *Service) folders(p *profile, st *hub.Status, cfg *config.Config, roots []string) []api.Folder {
	var out []api.Folder
	saved := map[string]int{}        // the entry of out for an open folder of roots
	terminals := map[string]string{} // the Git email of a folder that a terminal has open
	if st != nil {
		p.mu.Lock()
		for _, m := range st.Mounts {
			f := api.Folder{MountID: m.ID, Alias: m.Alias, Path: m.Root, GitEmail: m.GitEmail, Source: api.SourceOther}
			if i := slices.IndexFunc(roots, func(root string) bool { return settings.SameFolder(root, m.Root) }); i >= 0 {
				f.Saved = roots[i]
			}
			if _, mine := p.sessions[m.ID]; mine {
				f.Source = api.SourceMine
			} else if hub.IsSavedMount(m) {
				f.Source = api.SourceRun
			} else if _, known := terminals[m.Root]; !known {
				terminals[m.Root] = m.GitEmail
			}
			if _, known := saved[f.Saved]; f.Saved != "" && (!known || f.Source == api.SourceRun) {
				saved[f.Saved] = len(out)
			}
			out = append(out, f)
		}
		p.mu.Unlock()
	}
	for _, root := range roots {
		if i, open := saved[root]; open {
			if out[i].Source == api.SourceRun || contains(st.KeptFolders, root) {
				out[i].Source = api.SourceSaved // it stays when its terminal or window closes
			}
			continue
		}
		info, err := os.Stat(root)
		out = append(out, api.Folder{
			Alias: folderName(root), Path: root, Source: api.SourceSaved, Saved: root,
			Missing: err != nil || !info.IsDir() || !filepath.IsAbs(root),
		})
	}
	for i := range out {
		f := &out[i]
		known := !f.Missing
		if email, open := terminals[f.Path]; open {
			f.GitEmail = cmp.Or(f.GitEmail, email) // the Hub commits with the settings of the terminal
		} else if known && f.GitEmail == "" {
			// The Hub reads none for the folders that it opens itself, and Git can answer too
			// late for a folder of this program.
			f.GitEmail, known = s.email(f.Path)
		}
		f.CommitsBlocked = known && !config.MatchAllowedGitEmail(f.GitEmail, cfg.Git.AllowedGitEmails)
	}
	return out
}

func folderName(path string) string {
	path = strings.TrimRight(path, `/\`)
	return cmp.Or(path[strings.LastIndexAny(path, `/\`)+1:], path)
}

// email returns the Git email of a folder. Git answers too slowly for every state, so the
// first question returns nothing, and a later state has the answer.
func (s *Service) email(folder string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.emails[folder]
	if time.Since(e.asked) > emailAge {
		e.asked = time.Now()
		s.emails[folder] = e
		s.lookups.Go(func() {
			env := security.ScrubEnv(s.opts.Environ())
			_, value := gitops.EffectiveIdentity(gitops.ContextWithEnv(s.closing, env), folder)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.emails[folder] = email{value, true, time.Now()}
		})
	}
	return e.value, e.known
}

// SetAutoStart implements controlapi.API.
func (s *Service) SetAutoStart(_ context.Context, name string, on bool) error {
	p, err := s.profile(name)
	if err != nil {
		return err
	}
	return s.choose(func(c *panelChoices) { c.setAutoStart(p.name, on) })
}

func (c *panelChoices) setAutoStart(name string, on bool) {
	if c.AutoStart == nil {
		c.AutoStart = map[string]bool{}
	}
	c.AutoStart[name] = on
}

// firstAutoStart lets the Hub start with the program after a folder was saved, so that the
// folder is ready then. It reports whether that is new, and changes no earlier choice.
func (s *Service) firstAutoStart(name string) (isNew bool) {
	err := s.choose(func(c *panelChoices) {
		if _, chosen := c.AutoStart[name]; !chosen {
			c.setAutoStart(name, true)
			isNew = true
		}
	})
	return isNew && err == nil // after an error the switch still shows what applies
}

// StartChosen starts the Hub of every profile that SetAutoStart selected. State shows why
// one did not start.
func (s *Service) StartChosen(ctx context.Context) {
	var wg sync.WaitGroup
	for name, on := range s.choices().AutoStart {
		p, err := s.profile(name)
		if err != nil || !on {
			continue // an error means that the file was edited by hand
		}
		if _, err := os.Stat(p.dir); err != nil {
			continue // the profile is gone
		}
		wg.Go(func() {
			if err := s.StartHub(ctx, name); err != nil {
				p.setStartProblem(asProblem(err))
			}
		})
	}
	wg.Wait()
}
