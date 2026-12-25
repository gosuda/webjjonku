// Package control runs profiles for a control panel: it reads and saves settings,
// starts and stops Hubs, and keeps folders attached while its process lives.
package control

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/workspace"
)

const (
	startTimeout = 20 * time.Second
	stopTimeout  = 10 * time.Second
	gitTimeout   = 3 * time.Second // for the name and email of a folder that opens
	pollDelay    = 25 * time.Millisecond
	maxUndo      = 10
)

// Options configures a Service.
type Options struct {
	BaseConfigDir string // like --config-dir; empty selects the default location
	BinaryPath    string // program that has the _hub command; empty selects this one
	Version       string
	Environ       func() []string // environment of attached folders; nil selects os.Environ
	// Updates finds and installs newer versions of this program. Nil turns that off.
	Updates *update.Updater
	// StartGuard can refuse a Hub start. Tests use it to forbid outside connections.
	StartGuard func(*config.Config) error
}

// Service implements controlapi.API for the profiles on this computer.
type Service struct {
	opts Options

	mu       sync.Mutex // guards the maps and the update below
	profiles map[string]*profile
	emails   map[string]email  // by folder
	looks    map[string]*look  // by folder, the ones without an answer
	answers  map[string]answer // by folder, the last ones
	update   api.Update        // what is known about a newer version of this program
	lookups  sync.WaitGroup    // the running questions for emails
	closing  context.Context   // ends them
	close    context.CancelFunc

	panel    sync.Mutex // guards the file with the choices of the control panel
	updating sync.Mutex // one step of an update runs at a time
}

var _ api.API = (*Service)(nil)

// profile is what this process knows about one profile.
type profile struct {
	name, dir string

	// ops serializes everything that changes the profile or reads its keys.
	ops sync.Mutex

	mu       sync.Mutex // guards the fields below
	phase    api.Phase  // starting, stopping, or empty when no change runs
	sessions map[string]*hub.AttachSession
	restore  []folder // to attach again at the next start
	undo     []undoEntry
	undoSeq  int
	hubPID   int // the Hub that this process started, which can be gone
	relayLog relayLog

	startProblem *api.Error // why the last start failed
}

// relayLog is the newest recorded problem of the outside connection.
type relayLog struct {
	size   int64
	time   time.Time
	newest string
}

type folder struct{ path, alias string }

type undoEntry struct {
	id            string
	before, after map[string]json.RawMessage
	autoStart     bool // the save made the Hub start with the program
}

// New returns a Service. Close it to detach its folders.
func New(opts Options) *Service {
	if opts.Environ == nil {
		opts.Environ = os.Environ
	}
	s := &Service{opts: opts, profiles: map[string]*profile{}, emails: map[string]email{}, looks: map[string]*look{}, answers: map[string]answer{}}
	s.closing, s.close = context.WithCancel(context.Background())
	return s
}

// Owned lists the profiles that have a Hub from this process, or a folder that closes with
// it. A folder that was saved since the Hub started stays open. The caller can be a window
// that waits, so a Hub that does not answer soon counts as unsure.
func (s *Service) Owned() []api.Owned {
	var out []api.Owned
	for _, p := range s.known() {
		o := api.Owned{Profile: p.name}
		p.mu.Lock()
		for _, sess := range p.sessions {
			o.Folders = append(o.Folders, sess.Root)
		}
		pid := p.hubPID
		p.mu.Unlock()
		if pid != 0 {
			info, live, _ := lock.ReadLive(p.dir)
			o.Hub = live && info != nil && info.PID == pid
		}
		if len(o.Folders) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			st, err := p.live(ctx)
			cancel()
			switch {
			case err != nil:
				o.Unsure = !o.Hub
			case st == nil: // it stopped a moment ago
				o.Folders = nil
			default:
				o.Unsure = !o.Hub && !st.AcceptsSettings
				o.Ends = !o.Hub && !o.Unsure && !st.KeepsRunning
				o.Folders = slices.DeleteFunc(o.Folders, func(folder string) bool { return contains(st.KeptFolders, folder) })
			}
		}
		if o.Hub || len(o.Folders) > 0 {
			slices.Sort(o.Folders)
			out = append(out, o)
		}
	}
	return out
}

// Close detaches every folder of this process. Hubs keep running. It waits for a running
// operation, so that a restart does not end without a Hub.
func (s *Service) Close() error {
	var errs []error
	for _, p := range s.known() {
		p.ops.Lock()
		p.mu.Lock()
		for _, sess := range p.sessions {
			errs = append(errs, sess.Close())
		}
		p.mu.Unlock()
		p.ops.Unlock()
	}
	s.close()
	s.lookups.Wait()
	s.updating.Lock() // it removes its half of a download first
	defer s.updating.Unlock()
	return errors.Join(errs...)
}

// known returns the profiles that this service has used, by name.
func (s *Service) known() []*profile {
	s.mu.Lock()
	defer s.mu.Unlock()
	profiles := slices.Collect(maps.Values(s.profiles))
	slices.SortFunc(profiles, func(a, b *profile) int { return strings.Compare(a.name, b.name) })
	return profiles
}

func contains(folders []string, folder string) bool {
	return slices.ContainsFunc(folders, func(f string) bool { return settings.SameFolder(f, folder) })
}

func fail(code api.Code, format string, args ...any) *api.Error {
	return &api.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// internal turns an unexpected error into one that the control panel can show.
func internal(err error) error {
	if err == nil {
		return nil
	}
	return asProblem(err)
}

func asProblem(err error) *api.Error {
	if known, ok := errors.AsType[*api.Error](err); ok {
		return known
	}
	return fail(api.CodeInternal, "%v", err)
}

func (s *Service) profile(name string) (*profile, error) {
	if name = strings.TrimSpace(name); name == "" {
		name = hub.DefaultProfile
	}
	dir, err := hub.ResolveConfigDir(s.opts.BaseConfigDir, name)
	if err != nil {
		return nil, fail(api.CodeProfileName, "%v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.profiles[name]
	if p == nil {
		p = &profile{name: name, dir: dir, sessions: map[string]*hub.AttachSession{}}
		s.profiles[name] = p
	}
	return p, nil
}

// run executes one operation of a profile alone. The operation continues if its caller
// leaves, for example when a browser tab closes, because half a restart leaves no Hub.
// Every operation has its own time limits.
func (s *Service) run(ctx context.Context, name string, op func(context.Context, *profile) error) error {
	p, err := s.profile(name)
	if err != nil {
		return err
	}
	p.ops.Lock()
	defer p.ops.Unlock()
	return internal(op(context.WithoutCancel(ctx), p))
}

func (p *profile) setPhase(phase api.Phase) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phase = phase
}

func (p *profile) setStartProblem(problem *api.Error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startProblem = problem
}

// keepStartProblem keeps the reason of a failed start until a Hub runs or a setting changes.
func (p *profile) keepStartProblem(err error) {
	if err == nil {
		p.setStartProblem(nil)
	} else {
		p.setStartProblem(asProblem(err))
	}
}

func (p *profile) currentPhase() api.Phase {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase
}

// live returns the running Hub's status, or nil when the Hub is offline.
func (p *profile) live(ctx context.Context) (*hub.Status, error) {
	// A query takes the lock of an idle profile for a moment, and a Hub that starts then
	// stops again. A running Hub has this file, so look at it first.
	if _, err := os.Stat(filepath.Join(p.dir, lock.LockFileName)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	st, err := hub.QueryStatus(ctx, p.dir)
	if errors.Is(err, hub.ErrHubOffline) {
		return nil, nil
	}
	if err == nil && st.Config != nil && !slices.Contains(st.RestartPending, "port") {
		st.Config.Port = st.Port // differs after a start with --port 0
	}
	return st, err
}

// running is live for a change. A Hub that starts now has read the settings and the keys
// before, and it cannot take a change yet, so this waits until it answers or ends.
func (p *profile) running(ctx context.Context) (*hub.Status, error) {
	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); time.Sleep(pollDelay) {
		if st, err := p.live(ctx); err != nil || st != nil {
			return st, err
		}
		if _, err := os.Stat(filepath.Join(p.dir, lock.LockFileName)); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if _, held, _ := lock.ReadLive(p.dir); !held {
			return nil, nil
		}
	}
	return nil, errors.New("another hub holds this profile and does not answer")
}

func (p *profile) load() (*config.Config, error) {
	cfg, err := config.Load(p.dir)
	if err != nil {
		return nil, fail(api.CodeConfigInvalid, "%v", err)
	}
	return cfg, nil
}

// config returns the settings in effect: the running Hub's, or the saved ones.
func (p *profile) config(ctx context.Context) (*config.Config, *hub.Status, error) {
	st, err := p.running(ctx)
	if err != nil {
		return nil, nil, err
	}
	if st != nil && st.Config != nil {
		return st.Config, st, nil
	}
	cfg, err := p.load()
	return cfg, nil, err
}

func unconfirmed(risks, confirmed []settings.Risk) error {
	risks = slices.DeleteFunc(risks, func(r settings.Risk) bool { return slices.Contains(confirmed, r) })
	if len(risks) == 0 {
		return nil
	}
	return &api.Error{Code: api.CodeConfirmationRequired, Risks: risks}
}

// homeRisk returns settings.RiskHome if one of the folders is the home folder of the person
// or has it inside. It compares the folders and not their names, because a link, another
// letter case, and a short name lead to the same folder.
func homeRisk(folders []string) []settings.Risk {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	paths := []string{home}
	if target, err := filepath.EvalSymlinks(home); err == nil {
		paths = append(paths, target)
	}
	for _, folder := range folders {
		shared, err := os.Stat(folder)
		if err != nil || !filepath.IsAbs(folder) {
			continue // it cannot open
		}
		for _, dir := range paths {
			for last := ""; dir != last; dir, last = filepath.Dir(dir), dir {
				if info, err := os.Stat(dir); err == nil && os.SameFile(info, shared) {
					return []settings.Risk{settings.RiskHome}
				}
			}
		}
	}
	return nil
}

// StartHub implements controlapi.API.
func (s *Service) StartHub(ctx context.Context, name string) error {
	return s.run(ctx, name, s.start)
}

func (s *Service) start(ctx context.Context, p *profile) (err error) {
	p.setStartProblem(nil)
	if st, err := p.live(ctx); err != nil || st != nil {
		return err
	}
	defer func() { p.keepStartProblem(err) }()
	cfg, err := p.load()
	if err != nil {
		return err
	}
	if err := s.preflight(p, cfg, 0); err != nil && !p.startsElsewhere(err) {
		return err
	}
	p.setPhase(api.PhaseStarting)
	defer p.setPhase("")
	return s.launch(ctx, p)
}

// startsElsewhere reports whether the port is busy because another program starts this
// profile's Hub now. That Hub takes the profile lock before the port.
func (p *profile) startsElsewhere(err error) bool {
	if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodePortInUse {
		return false
	}
	_, locked, _ := lock.ReadLive(p.dir)
	return locked
}

// launch starts a checked Hub and attaches the folders that a restart detached.
func (s *Service) launch(ctx context.Context, p *profile) error {
	if s.opts.StartGuard != nil {
		cfg, err := p.load()
		if err != nil {
			return err
		}
		if err := s.opts.StartGuard(cfg); err != nil {
			return fail(api.CodeHubStartFailed, "%v", err)
		}
	}
	st, own, err := hub.StartDetached(ctx, p.dir, hub.SpawnHubOptions{
		BinaryPath:     s.opts.BinaryPath,
		ConfigDir:      s.opts.BaseConfigDir,
		Profile:        p.name,
		ExtraArgs:      []string{"--keep-hub"},
		StartupTimeout: startTimeout,
		// The Hub would use these when the saved value is empty, and the control panel
		// would show the value as not set.
		ExtraEnv: []string{"WEBJJONKU_KEY=", "WEBJJONKU_RELAY_TOKEN="},
	})
	if err != nil {
		return fail(api.CodeHubStartFailed, "%v", err)
	}

	p.mu.Lock()
	if own {
		p.hubPID = st.PID
	}
	restore := p.restore
	p.restore = nil
	p.mu.Unlock()
	return s.attachAll(ctx, p, slices.DeleteFunc(restore, func(f folder) bool {
		_, open := savedMount(st, f.path) // saved after a restart that failed
		return open
	}))
}

// savedMount returns the entry of a folder that the Hub opened by itself, or that it takes
// over from a terminal which ends. A second entry would show the folder to the apps twice.
func savedMount(st *hub.Status, dir string) (workspace.Mount, bool) {
	kept := contains(st.KeptFolders, dir)
	var found workspace.Mount
	for _, m := range st.Mounts {
		if !settings.SameFolder(m.Root, dir) {
			continue
		}
		if hub.IsSavedMount(m) {
			return m, true
		}
		if kept && found.ID == "" {
			found = m
		}
	}
	return found, found.ID != ""
}

func (s *Service) attachAll(ctx context.Context, p *profile, folders []folder) error {
	var lost []string
	for _, f := range folders {
		if _, err := s.attach(ctx, p, f); err != nil {
			lost = append(lost, f.path)
		}
	}
	if len(lost) > 0 {
		return fail(api.CodeFolderMissing, "%s", strings.Join(lost, ", "))
	}
	return nil
}

// preflight checks what would stop a Hub start, so that a running Hub is not stopped
// for nothing. boundPort is the port of the running Hub, or 0.
func (s *Service) preflight(p *profile, cfg *config.Config, boundPort int) error {
	if err := p.canOpen(cfg.Roots, ""); err != nil {
		return &api.Error{Code: api.CodeFolderMissing, Field: settings.Roots, Message: err.Error()}
	}
	if err := p.canOpen(cfg.Roots, cfg.ActiveRoot); err != nil {
		return &api.Error{Code: api.CodeMainFolder, Field: settings.ActiveRoot, Message: err.Error()}
	}
	if cfg.Port != boundPort && !portFree(cfg.Port) {
		e := &api.Error{Code: api.CodePortInUse, Field: "port", Message: strconv.Itoa(cfg.Port)}
		if free, err := s.freePort(cfg.Port + 1); err == nil {
			e.Suggestion = strconv.Itoa(free)
		}
		return e
	}
	return nil
}

// canOpen checks folders with the rules of the Hub. The Hub also takes a path such as ".",
// which `serve --root .` can leave in config.json, but it leads to another folder in each
// program.
func (p *profile) canOpen(roots []string, active string) error {
	for _, folder := range append([]string{active}, roots...) {
		if folder != "" && !filepath.IsAbs(folder) {
			return fmt.Errorf("%q is not a full path", folder)
		}
	}
	m, err := workspace.NewManager(roots, active, workspace.WithConfigDir(p.dir))
	if err != nil {
		return err
	}
	return m.Close()
}

// portFree tries more than once, because the same test in another program holds the port for
// a moment. On Linux, two tests at the same moment can both fail. The pauses differ, so that
// they do not meet again.
func portFree(port int) bool {
	for try := range 4 {
		if try > 0 {
			time.Sleep(20*time.Millisecond + rand.N(60*time.Millisecond))
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			return ln.Close() == nil
		}
	}
	return false
}

// freePort returns the first port from start that is free and that no profile saves.
func (s *Service) freePort(start int) (int, error) {
	names, err := s.profileNames()
	if err != nil {
		return 0, err
	}
	saved := map[int]bool{}
	for _, name := range names {
		if dir, err := hub.ResolveConfigDir(s.opts.BaseConfigDir, name); err == nil {
			if cfg, err := config.Load(dir); err == nil {
				saved[cfg.Port] = true
			}
		}
	}
	for port := start; port <= min(start+500, 65535); port++ {
		if !saved[port] && portFree(port) {
			return port, nil
		}
	}
	return 0, errors.New("no free port found")
}

// StopHub implements controlapi.API.
func (s *Service) StopHub(ctx context.Context, name string) error {
	return s.run(ctx, name, func(ctx context.Context, p *profile) error {
		p.mu.Lock()
		p.restore = nil
		p.mu.Unlock()
		p.setPhase(api.PhaseStopping)
		defer p.setPhase("")
		return p.stop(ctx)
	})
}

// stop returns when the Hub has released the profile.
func (p *profile) stop(ctx context.Context) error {
	if err := hub.SendShutdown(ctx, p.dir); err != nil && !errors.Is(err, hub.ErrHubOffline) {
		return err
	}
	deadline := time.Now().Add(stopTimeout)
	for time.Now().Before(deadline) {
		if _, live, err := lock.ReadLive(p.dir); err == nil && !live {
			p.mu.Lock()
			p.hubPID = 0
			clear(p.sessions)
			p.mu.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollDelay):
		}
	}
	return errors.New("the hub did not stop in time")
}

// RestartHub implements controlapi.API.
func (s *Service) RestartHub(ctx context.Context, name string, confirmed []settings.Risk) error {
	return s.run(ctx, name, func(ctx context.Context, p *profile) error {
		st, err := p.live(ctx)
		if err != nil {
			return err
		}
		if st == nil {
			return s.start(ctx, p)
		}
		cfg, err := p.load()
		if err != nil {
			return err
		}
		if err := unconfirmed(settings.Risks(st.Config, cfg), confirmed); err != nil {
			return err
		}
		if err := s.preflight(p, cfg, st.Port); err != nil {
			return err
		}

		p.mu.Lock()
		p.restore = nil
		for _, sess := range p.sessions {
			if !contains(cfg.Roots, sess.Root) {
				p.restore = append(p.restore, folder{sess.Root, sess.Alias})
			}
		}
		p.mu.Unlock()
		// The folder that opens first is the main one if none is saved.
		holdsMain := func(f folder) int {
			if settings.Inside([]string{f.path}, st.MainFolder) {
				return len(f.path)
			}
			return 0
		}
		slices.SortFunc(p.restore, func(a, b folder) int {
			return cmp.Or(holdsMain(b)-holdsMain(a), strings.Compare(a.path, b.path))
		})

		p.setPhase(api.PhaseStopping)
		defer p.setPhase("")
		if err := p.stop(ctx); err != nil {
			return err
		}
		p.setPhase(api.PhaseStarting)
		err = s.launch(ctx, p)
		p.keepStartProblem(err)
		return err
	})
}

// Attach implements controlapi.API.
func (s *Service) Attach(ctx context.Context, name, path, alias string, confirmed []settings.Risk) (api.Folder, error) {
	var out api.Folder
	err := s.run(ctx, name, func(ctx context.Context, p *profile) error {
		dir, err := existingDir(path)
		if err != nil {
			return err
		}
		if err := unconfirmed(homeRisk([]string{dir}), confirmed); err != nil {
			return err
		}
		if err := s.start(ctx, p); err != nil {
			return err
		}
		if st, err := p.live(ctx); err != nil {
			return err
		} else if st != nil {
			if m, open := savedMount(st, dir); open {
				out = api.Folder{MountID: m.ID, Alias: m.Alias, Path: m.Root, Source: api.SourceSaved}
				return nil
			}
		}
		sess, err := s.attach(ctx, p, folder{dir, alias})
		if err != nil {
			return &api.Error{Code: api.CodeFolderMissing, Message: err.Error()}
		}
		out = api.Folder{MountID: sess.MountID, Alias: sess.Alias, Path: sess.Root, Source: api.SourceMine}
		return nil
	})
	return out, err
}

func existingDir(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fail(api.CodeFolderMissing, "%q is not a full path", path)
	}
	dir := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", fail(api.CodeFolderMissing, "%q is not a folder", dir)
	}
	return dir, nil
}

// attach returns the existing session if this process attached the folder before.
func (s *Service) attach(ctx context.Context, p *profile, f folder) (*hub.AttachSession, error) {
	p.mu.Lock()
	for _, sess := range p.sessions {
		if sess.Root == f.path {
			p.mu.Unlock()
			return sess, nil
		}
	}
	p.mu.Unlock()

	gitCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	req := hub.NewAttachRequest(gitCtx, f.path, f.alias, s.opts.Environ())
	cancel()
	sess, err := hub.Attach(ctx, p.dir, req)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.sessions[sess.MountID] = sess
	p.mu.Unlock()
	go func() { // the Hub stopped, or Detach closed the connection
		<-sess.Done
		_ = sess.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.sessions[sess.MountID] == sess {
			delete(p.sessions, sess.MountID)
		}
	}()
	return sess, nil
}

// Detach implements controlapi.API.
func (s *Service) Detach(ctx context.Context, name, mountID string) error {
	return s.run(ctx, name, func(ctx context.Context, p *profile) error {
		p.mu.Lock()
		sess := p.sessions[mountID]
		p.mu.Unlock()
		if sess == nil {
			return fail(api.CodeNotFound, "folder %q belongs to another terminal", mountID)
		}
		return p.detach(ctx, sess)
	})
}

// detach returns when the Hub has closed the folder.
func (p *profile) detach(ctx context.Context, sess *hub.AttachSession) error {
	if err := sess.Close(); err != nil {
		return err
	}
	for deadline := time.Now().Add(stopTimeout); time.Now().Before(deadline); time.Sleep(pollDelay) {
		st, err := p.live(ctx)
		if err != nil {
			return err
		}
		if st == nil || !slices.ContainsFunc(st.Mounts, func(m workspace.Mount) bool { return m.ID == sess.MountID }) {
			return nil
		}
	}
	return errors.New("the hub did not detach the folder in time")
}

// release detaches the folders that this process attached and that are in paths.
func (p *profile) release(ctx context.Context, paths []string) error {
	p.mu.Lock()
	sessions := slices.Collect(maps.Values(p.sessions))
	p.mu.Unlock()
	for _, sess := range sessions {
		if !contains(paths, sess.Root) {
			continue
		}
		if err := p.detach(ctx, sess); err != nil {
			return err
		}
	}
	return nil
}
