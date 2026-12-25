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
		ctx, cancel := context.WithTimeout(ctx, summaryTime)
		defer cancel()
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
	out.Running, out.Outdated = st != nil, st != nil && s.outdated(st)
	out.Write, out.Shell, out.Push = rights.AllowWrite, rights.AllowShell, rights.Git.AllowPush
	out.Folders = s.folders(p, st, rights, cfg.Roots)
	return out
}

const (
	summaryTime = 2 * time.Second        // how long the state waits for the Hub of any profile
	firstTime   = 2 * time.Second        // for an answer about a folder without an earlier one
	lookTime    = 500 * time.Millisecond // for an answer if an earlier one still counts
	answerAge   = time.Minute            // how long the last answer counts if the next one is late
)

var stat = os.Stat // tests change it

// answer is what a folder was at a time.
type answer struct {
	target string // see settings.Target
	exists bool
	at     time.Time
}

func (a answer) counts() bool { return time.Since(a.at) < answerAge }

// look asks what a folder is now. A folder on a network drive that is away answers after a
// long time or never, so nothing waits for it for long.
type look struct {
	until time.Time // the end of the wait
	last  answer    // the one before
	done  chan struct{}
	now   answer // after done is closed
}

// look starts to look at a folder, or joins a look that still waits for its answer.
func (s *Service) look(folder string) *look {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.looks[folder]; l != nil {
		return l
	}
	last, wait := s.answers[folder], firstTime
	if last.counts() {
		wait = lookTime
	}
	l := &look{until: time.Now().Add(wait), last: last, done: make(chan struct{})}
	s.looks[folder] = l
	go func() {
		info, err := stat(folder)
		exists := err == nil && info.IsDir() && filepath.IsAbs(folder)
		l.now = answer{settings.Target(folder), exists, time.Now()}
		s.mu.Lock()
		s.answers[folder] = l.now
		delete(s.looks, folder)
		s.mu.Unlock()
		close(l.done)
	}()
	return l
}

// result waits for the answer. On a busy computer each folder can be late, so the last answer
// still counts then. Without one, the target is the folder itself.
func (l *look) result(folder string) (target string, exists bool) {
	select {
	case <-l.done:
	case <-time.After(time.Until(l.until)):
	}
	select { // both can be true: the time can be over because of another folder
	case <-l.done:
		return l.now.target, l.now.exists
	default:
	}
	if l.last.counts() {
		return l.last.target, l.last.exists
	}
	return folder, false
}

// folders lists what is open in a running Hub, and then the saved folders that are not.
func (s *Service) folders(p *profile, st *hub.Status, cfg *config.Config, roots []string) []api.Folder {
	var out []api.Folder
	looks := map[string]*look{}
	paths := slices.Clone(roots)
	if st != nil {
		paths = append(paths, st.KeptFolders...)
		for _, m := range st.Mounts {
			paths = append(paths, m.Root)
		}
	}
	for _, path := range paths {
		looks[path] = s.look(path)
	}
	targets, exists := map[string]string{}, map[string]bool{}
	for path, l := range looks {
		targets[path], exists[path] = l.result(path)
	}
	same := func(a, b string) bool { return settings.SameTarget(targets[a], targets[b]) }

	saved := map[string]int{}        // the entry of out for an open folder of roots
	terminals := map[string]string{} // the Git email of a folder that a terminal has open
	if st != nil {
		p.mu.Lock()
		for _, m := range st.Mounts {
			f := api.Folder{MountID: m.ID, Alias: m.Alias, Path: m.Root, GitEmail: m.GitEmail, Source: api.SourceOther}
			if i := slices.IndexFunc(roots, func(root string) bool { return same(root, m.Root) }); i >= 0 {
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
			if out[i].Source == api.SourceRun || slices.ContainsFunc(st.KeptFolders, func(kept string) bool { return same(kept, root) }) {
				out[i].Source = api.SourceSaved // it stays when its terminal or window closes
			}
			continue
		}
		out = append(out, api.Folder{
			Alias: folderName(root), Path: root, Source: api.SourceSaved, Saved: root,
			Missing: !exists[root],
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
