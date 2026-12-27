package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/cli"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/relay"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/tunnel"
)

// The service starts its own program with the _hub command, so this test program must
// answer to it as webjjonku and webjjonku-gui do. With the name git it is a slow one.
func TestMain(m *testing.M) {
	if exe, _ := os.Executable(); strings.EqualFold(strings.TrimSuffix(filepath.Base(exe), ".exe"), "git") {
		if slices.Contains(os.Args, "add") || os.Getenv("SLOW_GIT") != "" {
			time.Sleep(time.Minute)
		}
		cmd := exec.Command(os.Getenv("REAL_GIT"), os.Args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		_ = cmd.Run()
		os.Exit(cmd.ProcessState.ExitCode())
	}
	if len(os.Args) > 1 && slices.Contains([]string{"_hub", "serve", "config"}, os.Args[1]) {
		tunnel.Register(config.TunnelProviderPortal, newPortalHere)
		p, _ := tunnel.New(config.TunnelProviderPortal, tunnel.Options{Config: config.Default()})
		if _, ok := p.(portalHere); !ok {
			os.Exit(3) // this Hub would connect to a real server
		}
		if err := cli.Execute(context.Background()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const profile = "" // the default profile

var usedPorts sync.Map

// freePort never returns the same port twice, because tests run at the same time.
func freePort(t *testing.T) int {
	t.Helper()
	for {
		// Systems give away the ports from 32768 up, also while a Hub of a test restarts.
		port := 20000 + rand.IntN(12000)
		if _, used := usedPorts.LoadOrStore(port, true); used {
			continue
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = ln.Close()
			return port
		}
	}
}

// localOnly forbids every connection to a server that is not on this computer.
func localOnly(t *testing.T) func(*config.Config) error {
	return func(cfg *config.Config) error {
		switch provider := cfg.EffectiveTunnelProvider(); {
		case provider == config.TunnelProviderPortal,
			provider == config.TunnelProviderRelay && !strings.HasPrefix(cfg.Relay.URL, "http://127.0.0.1:"):
			t.Errorf("a test tried to open a %s connection", provider)
			return errors.New("outside connection")
		}
		return nil
	}
}

func options(t *testing.T, dir string) control.Options {
	return control.Options{BaseConfigDir: dir, StartGuard: localOnly(t)}
}

// newService returns a service on an empty config directory with a free port.
func newService(t *testing.T, change func(*control.Options)) (*control.Service, string) {
	t.Helper()
	return guardedService(t, localOnly(t), change)
}

// guardedService also keeps the guard if change sets another one.
func guardedService(t *testing.T, guard func(*config.Config) error, change func(*control.Options)) (*control.Service, string) {
	t.Helper()
	dir := realDir(t)
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake = freePort(t), false
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	opts := control.Options{BaseConfigDir: dir}
	if change != nil {
		change(&opts)
	}
	own := opts.StartGuard
	opts.StartGuard = func(cfg *config.Config) error {
		if err := guard(cfg); err != nil || own == nil {
			return err
		}
		return own(cfg)
	}
	s := control.New(opts)
	t.Cleanup(func() {
		if err := s.StopHub(context.Background(), profile); err != nil {
			t.Errorf("stop: %v", err)
		}
		_ = s.Close()
	})
	return s, dir
}

// newProfile creates a profile with a port that no other test uses.
func newProfile(t *testing.T, s *control.Service, name string, restricted bool) {
	t.Helper()
	if err := s.CreateProfile(t.Context(), name, restricted); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(t.Context(), name, vals(t, map[string]any{"port": freePort(t)}), nil); err != nil {
		t.Fatal(err)
	}
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func vals(t *testing.T, in map[string]any) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	for id, v := range in {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = raw
	}
	return out
}

func save(t *testing.T, s *control.Service, in map[string]any, confirmed ...settings.Risk) api.SaveResult {
	t.Helper()
	res, err := s.Save(t.Context(), profile, vals(t, in), confirmed)
	if err != nil {
		t.Fatalf("Save(%v): %v", in, err)
	}
	return res
}

func state(t *testing.T, s *control.Service) api.State {
	t.Helper()
	st, err := s.State(t.Context(), profile)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	return st
}

func onDisk(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func wantCode(t *testing.T, err error, code api.Code) *api.Error {
	t.Helper()
	e, ok := errors.AsType[*api.Error](err)
	if !ok || e.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	return e
}

func TestSaveAndUndoWithTheHubOffline(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	res := save(t, s, map[string]any{"allowWrite": false})
	if onDisk(t, dir).AllowWrite || !slices.Equal(res.Changed, []string{"allowWrite"}) {
		t.Fatalf("result = %+v, allowWrite on disk = %v", res, onDisk(t, dir).AllowWrite)
	}
	// Undo brings writes back without a question, because writes were on before.
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	if !onDisk(t, dir).AllowWrite {
		t.Fatal("Undo did not restore allowWrite")
	}
	_, err := s.Undo(t.Context(), profile, res.UndoID)
	wantCode(t, err, api.CodeUndoExpired)
}

func TestUndoRestoresTheRelayThatOffCleared(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	save(t, s, map[string]any{"tunnel.provider": "relay", "relay.url": "https://relay.example.com", "relay.token": "secret-token"}, settings.RiskRelay)
	off := save(t, s, map[string]any{"tunnel.provider": "off"})
	if got := onDisk(t, dir).Relay.URL; got != "" {
		t.Fatalf("relay address after off = %q", got)
	}
	if _, err := s.Undo(t.Context(), profile, off.UndoID); err != nil {
		t.Fatal(err)
	}
	if cfg := onDisk(t, dir); cfg.Relay.URL != "https://relay.example.com" || cfg.EffectiveTunnelProvider() != "relay" {
		t.Fatalf("after Undo: %+v %+v", cfg.Relay, cfg.Tunnel)
	}
	save(t, s, map[string]any{"tunnel.provider": "off"})
}

func TestUndoRefusesAfterALaterChange(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	first := save(t, s, map[string]any{"snapCompact.minTokens": 10})
	save(t, s, map[string]any{"snapCompact.minTokens": 20})
	_, err := s.Undo(t.Context(), profile, first.UndoID)
	wantCode(t, err, api.CodeUndoExpired)
	if got := onDisk(t, dir).SnapCompact.MinTokens; got != 20 {
		t.Fatalf("minTokens = %d, want the later value", got)
	}
}

func TestSaveAsksBeforeARiskAndNamesABadField(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	save(t, s, map[string]any{"allowWrite": false})
	_, err := s.Save(t.Context(), profile, vals(t, map[string]any{"allowWrite": true}), nil)
	if e := wantCode(t, err, api.CodeConfirmationRequired); !slices.Equal(e.Risks, []settings.Risk{settings.RiskWrite}) {
		t.Fatalf("risks = %v", e.Risks)
	}
	if onDisk(t, dir).AllowWrite {
		t.Fatal("an unconfirmed risk was saved")
	}
	// A relay address alone connects the computer to the outside.
	_, err = s.Save(t.Context(), profile, vals(t, map[string]any{"relay.url": "https://relay.example.com"}), nil)
	wantCode(t, err, api.CodeConfirmationRequired)

	_, err = s.Save(t.Context(), profile, vals(t, map[string]any{"port": 0}), nil)
	if e := wantCode(t, err, api.CodeInvalidValue); e.Field != "port" {
		t.Fatalf("field = %q", e.Field)
	}
	_, err = s.Save(t.Context(), profile, vals(t, map[string]any{"activeRoot": realDir(t)}), nil)
	wantCode(t, err, api.CodeMainFolder)
}

func TestReadingAnOfflineProfileCreatesNothing(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	st := state(t, s)
	secrets, err := s.Secrets(t.Context(), profile)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != api.PhaseOffline || secrets.Ready || secrets.BearerKey != "" {
		t.Fatalf("phase = %s, secrets = %+v", st.Phase, secrets)
	}
	if _, err := os.Stat(filepath.Join(dir, auth.StateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading created %s: %v", auth.StateFileName, err)
	}
}

func TestStateNeverHoldsASecret(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	pinned := strings.Repeat("s3cret", 5)
	save(t, s, map[string]any{"auth.staticKey": pinned, "relay.token": "relay-t0ken"})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	st := state(t, s)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), pinned) || strings.Contains(string(raw), "relay-t0ken") {
		t.Fatalf("State holds a secret: %s", raw)
	}
	if string(st.Values["auth.staticKey"]) != `{"set":true}` || !st.SignIn.PinnedKey {
		t.Fatalf("staticKey = %s, sign-in = %+v", st.Values["auth.staticKey"], st.SignIn)
	}
	secrets, err := s.Secrets(t.Context(), profile)
	if err != nil || secrets.BearerKey != pinned || secrets.Settings["relay.token"] != "relay-t0ken" {
		t.Fatalf("Secrets = %+v, %v", secrets, err)
	}
	wantCode(t, s.RotateKeys(t.Context(), profile), api.CodeStaticKeyPinned)
}

func TestLiveSaveReportsWhatNeedsARestart(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	folder := realDir(t)
	attached, err := s.Attach(t.Context(), profile, folder, "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	if attached.Path != folder || attached.Source != api.SourceMine {
		t.Fatalf("attached = %+v", attached)
	}

	port := freePort(t)
	res := save(t, s, map[string]any{"port": port, "allowShell": false})
	if !slices.Equal(res.Pending, []string{"port"}) {
		t.Fatalf("pending = %v, want only the port", res.Pending)
	}
	if st := state(t, s); !slices.Equal(st.RestartPending, []string{"port"}) || onDisk(t, dir).Port != port {
		t.Fatalf("restart pending = %v, port on disk = %d", st.RestartPending, onDisk(t, dir).Port)
	}
	if err := s.RestartHub(t.Context(), profile, nil); err != nil {
		t.Fatal(err)
	}
	st := state(t, s)
	if st.Phase != api.PhaseRunning || st.Port != port || len(st.RestartPending) != 0 {
		t.Fatalf("after restart: phase %s, port %d, pending %v", st.Phase, st.Port, st.RestartPending)
	}
	if len(st.Folders) != 1 || st.Folders[0].Path != folder || st.Folders[0].Alias != "work" || st.Folders[0].Source != api.SourceMine {
		t.Fatalf("folders after restart = %+v", st.Folders)
	}
	if owned := s.Owned(); len(owned) != 1 || !owned[0].Hub || !slices.Equal(owned[0].Folders, []string{folder}) {
		t.Fatalf("owned = %+v", owned)
	}
	if err := s.Detach(t.Context(), profile, st.Folders[0].MountID); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); len(st.Folders) != 0 || st.Phase != api.PhaseRunning {
		t.Fatalf("after detach: %s %+v", st.Phase, st.Folders)
	}
}

func TestRestartIsRefusedBeforeTheHubStops(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	before, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	stillRunning := func(why string) {
		t.Helper()
		now, err := hub.QueryStatus(t.Context(), dir)
		if err != nil || now.PID != before.PID {
			t.Fatalf("%s: the running hub was disturbed: %v", why, err)
		}
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	busyPort := busy.Addr().(*net.TCPAddr).Port
	moved := save(t, s, map[string]any{"port": busyPort})
	e := wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodePortInUse)
	if n, err := strconv.Atoi(e.Suggestion); err != nil || n == busyPort {
		t.Fatalf("suggestion = %q", e.Suggestion)
	}
	stillRunning("busy port")
	if _, err := s.Undo(t.Context(), profile, moved.UndoID); err != nil {
		t.Fatal(err)
	}

	// The folder of a saved entry goes away later, and the entry stays in the file.
	cfg := onDisk(t, dir)
	cfg.Roots = []string{filepath.Join(realDir(t), "gone")}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeFolderMissing)
	stillRunning("missing folder")

	// The Hub refuses folders inside its own config directory.
	private := filepath.Join(dir, "inside")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = s.Save(t.Context(), profile, vals(t, map[string]any{"roots": []string{private}}), nil)
	wantCode(t, err, api.CodeFolderMissing)
}

func TestFoldersReturnAfterAFailedRestart(t *testing.T) {
	t.Parallel()
	var refuse error
	s, _ := newService(t, func(o *control.Options) {
		o.StartGuard = func(*config.Config) error { return refuse }
	})
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	refuse = errors.New("no start now")
	wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeHubStartFailed)
	if st := state(t, s); st.Phase != api.PhaseOffline {
		t.Fatalf("phase = %s, want offline", st.Phase)
	}
	refuse = nil
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Path != folder {
		t.Fatalf("folders = %+v", st.Folders)
	}
}

// The folder of a failed restart can be saved before the next start.
func TestAFolderOfAFailedRestartOpensOnce(t *testing.T) {
	t.Parallel()
	var refuse error
	s, dir := newService(t, func(o *control.Options) {
		o.StartGuard = func(*config.Config) error { return refuse }
	})
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	refuse = errors.New("no start now")
	wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeHubStartFailed)
	refuse = nil
	save(t, s, map[string]any{"roots": []string{folder}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil || len(st.Mounts) != 1 || st.Mounts[0].Root != folder {
		t.Fatalf("open: %+v, %v", st.Mounts, err)
	}
}

// A person must still see the settings and the other profiles.
func TestAHubThatDoesNotAnswerHidesNothing(t *testing.T) {
	t.Parallel()
	dir := realDir(t)
	cfg := config.Default()
	cfg.Port = 4321
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held, err := lock.Acquire(dir, lock.InstanceInfo{IPCNetwork: "tcp", IPCAddress: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	s := control.New(options(t, dir))
	newProfile(t, s, "work", false)
	st, err := s.State(t.Context(), profile)
	if err != nil {
		t.Fatal(err)
	}
	if string(st.Values["port"]) != "4321" || len(st.Profiles) != 2 {
		t.Fatalf("values = %s, profiles = %+v", st.Values["port"], st.Profiles)
	}
	var shown map[string]any
	if raw, err := json.Marshal(st); err != nil || json.Unmarshal(raw, &shown) != nil {
		t.Fatal(err)
	}
	if text, _ := shown["noAnswer"].(string); text == "" || st.PID != os.Getpid() || st.Phase != api.PhaseOffline {
		t.Fatalf("problem %q, process %d, phase %s", text, st.PID, st.Phase)
	}
}

// A browser tab that closes cancels its request, and Ctrl+C closes the service. Neither
// may leave the Hub stopped between the two halves of a restart.
func TestRestartFinishesWithoutItsCaller(t *testing.T) {
	t.Parallel()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var s *control.Service
	restarting, closed := false, make(chan struct{})
	s, _ = newService(t, func(o *control.Options) {
		o.StartGuard = func(*config.Config) error { // runs between the stop and the start
			if !restarting {
				return nil
			}
			leave()
			go func() {
				_ = s.Close()
				close(closed)
			}()
			select {
			case <-closed:
				t.Error("Close did not wait for the restart")
			case <-time.After(100 * time.Millisecond):
			}
			return nil
		}
	})
	if err := s.StartHub(ctx, profile); err != nil {
		t.Fatal(err)
	}
	restarting = true
	if err := s.RestartHub(ctx, profile, nil); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); st.Phase != api.PhaseRunning {
		t.Fatalf("phase = %s", st.Phase)
	}
	<-closed
}

// Reading the state probes the profile lock, which a starting Hub needs.
func TestStateAndSaveDuringAStart(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	started := make(chan error, 1)
	go func() { started <- s.StartHub(context.Background(), profile) }()

	var saved sync.WaitGroup
	saved.Go(func() {
		if _, err := s.Save(context.Background(), profile, map[string]json.RawMessage{"allowShell": json.RawMessage("false")}, nil); err != nil {
			t.Errorf("Save during a start: %v", err)
		}
	})
	seen := map[api.Phase]bool{}
	for done := false; !done; {
		select {
		case err := <-started:
			if err != nil {
				t.Fatalf("StartHub: %v", err)
			}
			done = true
		default:
			seen[state(t, s).Phase] = true
		}
	}
	saved.Wait()
	if !seen[api.PhaseStarting] {
		t.Fatalf("phases = %v, want starting", seen)
	}
	live, err := hub.QueryStatus(t.Context(), dir)
	if err != nil || live.Config.AllowShell || onDisk(t, dir).AllowShell {
		t.Fatalf("a save during a start was lost: %v", err)
	}
}

func TestHubReportsWhyItCannotStart(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := os.WriteFile(filepath.Join(dir, auth.StateFileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	e := wantCode(t, s.StartHub(t.Context(), profile), api.CodeHubStartFailed)
	if !strings.Contains(e.Message, auth.StateFileName) {
		t.Fatalf("message = %q, want the reason from the hub", e.Message)
	}
	if took := time.Since(begin); took > 6*time.Second {
		t.Fatalf("the failure took %s, want it as soon as the hub stops", took)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".hub-start-*"))
	if len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestKeysInTheEnvironmentDoNotOverrideTheProfile(t *testing.T) {
	t.Setenv("WEBJJONKU_KEY", strings.Repeat("e", 30))
	s, _ := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); st.SignIn.PinnedKey {
		t.Fatal("the hub uses a key that the control panel shows as not set")
	}
}

func TestDamagedConfigKeepsProfilesAndHealthAvailable(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	path := filepath.Join(dir, config.ConfigFileName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := state(t, s)
	if st.ConfigError == nil || st.ConfigError.Code != api.CodeConfigInvalid || len(st.Profiles) != 1 || !st.Profiles[0].Unreadable {
		t.Fatalf("state = %+v", st)
	}
	doctor, err := s.Doctor(t.Context(), profile)
	if err != nil || doctor.Healthy {
		t.Fatalf("doctor = %+v, %v", doctor, err)
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateProfileGetsItsOwnPortAndLimits(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.CreateProfile(t.Context(), "first", false); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProfile(t.Context(), "second", true); err != nil {
		t.Fatal(err)
	}
	first := onDisk(t, filepath.Join(dir, "profiles", "first"))
	second := onDisk(t, filepath.Join(dir, "profiles", "second"))
	if first.Port == second.Port || !first.AllowWrite {
		t.Fatalf("ports %d and %d, first allows writes: %v", first.Port, second.Port, first.AllowWrite)
	}
	if second.AllowWrite || second.AllowShell || second.Git.AllowPush {
		t.Fatalf("restricted profile = %+v", second)
	}
	wantCode(t, s.CreateProfile(t.Context(), "first", false), api.CodeProfileExists)
	wantCode(t, s.CreateProfile(t.Context(), "default", false), api.CodeProfileExists)
	wantCode(t, s.CreateProfile(t.Context(), "no/slash", false), api.CodeProfileName)
	if st := state(t, s); len(st.Profiles) != 3 {
		t.Fatalf("profiles = %+v", st.Profiles)
	}
}

func TestFolderOfAnotherTerminalStays(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	other, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: realDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	wantCode(t, s.Detach(t.Context(), profile, other.MountID), api.CodeNotFound)
	if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Source != api.SourceOther {
		t.Fatalf("folders = %+v", st.Folders)
	}
}

// "Stop the Hub and close" must never stop a Hub that another program started, also not in
// a profile whose Hub this program started before.
func TestAHubBelongsToTheProgramThatStartedIt(t *testing.T) {
	t.Parallel()
	first, dir := newService(t, nil)
	second := control.New(options(t, dir))
	t.Cleanup(func() { _ = second.Close() })
	mine := func(s *control.Service) bool {
		return slices.ContainsFunc(s.Owned(), func(o api.Owned) bool { return o.Hub })
	}
	if err := first.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if !mine(first) || mine(second) {
		t.Fatalf("after the start: %v %v", mine(first), mine(second))
	}
	if err := second.StopHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if err := second.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if mine(first) || !mine(second) {
		t.Errorf("after the other program started it again: %v %v", mine(first), mine(second))
	}
	if err := second.StopHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}

	errs := make(chan error)
	for _, s := range []*control.Service{first, second} {
		go func() { errs <- s.StartHub(t.Context(), profile) }()
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	if mine(first) == mine(second) {
		t.Errorf("after two starts at once: %v %v", mine(first), mine(second))
	}
}

// olderHub answers as a Hub from before this change, and it opens every folder. It gives no
// answer at all to a request that answers refuses.
func olderHub(t *testing.T, answers func(hub.Request) bool) string {
	t.Helper()
	dir := realDir(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held, err := lock.Acquire(dir, lock.InstanceInfo{IPCNetwork: "tcp", IPCAddress: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req hub.Request
			_ = json.NewDecoder(conn).Decode(&req)
			answer := map[string]any{"type": "ok", "status": map[string]any{"port": 1, "config": config.Default()}}
			if req.Action == hub.ActionAttach {
				answer["mountId"], answer["root"] = "1", req.Attach.Root
			}
			answered := answers(req)
			if answered {
				_ = json.NewEncoder(conn).Encode(answer)
			}
			if !answered || req.Action == hub.ActionAttach {
				t.Cleanup(func() { _ = conn.Close() }) // the folder is open as long as the connection
				continue
			}
			_ = conn.Close()
		}
	}()
	return dir
}

// The program must not promise that such a Hub stops, because it can also be one that stays.
func TestNobodyKnowsWhetherAnOlderHubEnds(t *testing.T) {
	t.Parallel()
	var silent atomic.Bool
	s := control.New(options(t, olderHub(t, func(hub.Request) bool { return !silent.Load() })))
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	want := []api.Owned{{Profile: hub.DefaultProfile, Folders: []string{folder}, Unsure: true}}
	if got := s.Owned(); !reflect.DeepEqual(got, want) {
		t.Fatalf("owned = %+v, want %+v", got, want)
	}
	// The window asks this before it closes, and it stands still during the wait.
	silent.Store(true)
	before := time.Now()
	if got := s.Owned(); !reflect.DeepEqual(got, want) {
		t.Fatalf("of a silent Hub: owned = %+v, want %+v", got, want)
	}
	if took := time.Since(before); took > 3*time.Second {
		t.Fatalf("a silent Hub delays the window for %s", took)
	}
}

// Such a Hub ignores the new patch field and would report success.
func TestSaveRefusesAnOlderHub(t *testing.T) {
	t.Parallel()
	var patched atomic.Bool
	s := control.New(options(t, olderHub(t, func(req hub.Request) bool {
		patched.Store(patched.Load() || req.Action == hub.ActionConfigPatch)
		return true
	})))
	_, err := s.Save(t.Context(), profile, vals(t, map[string]any{"port": 4001}), nil)
	wantCode(t, err, api.CodeHubOutdated)
	if patched.Load() {
		t.Fatal("the older hub received a patch that it cannot understand")
	}
}

func TestListDirsShowsOnlyFolders(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	dir := realDir(t)
	for _, name := range []string{".cache", "Sub"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListDirs(t.Context(), dir)
	if err != nil || len(got.Dirs) != 2 || got.Dirs[0].Name != "Sub" || got.Dirs[1].Name != ".cache" || got.Parent != filepath.Dir(dir) {
		t.Fatalf("ListDirs = %+v, %v", got, err)
	}
	link := otherNames(t, dir)[0]
	if got, err := s.ListDirs(t.Context(), filepath.Dir(link)); err != nil || len(got.Dirs) != 1 || got.Dirs[0].Path != link {
		t.Errorf("with a link to a folder: ListDirs = %+v, %v", got, err)
	}
	if top, err := s.ListDirs(t.Context(), ""); err != nil || len(top.Dirs) == 0 {
		t.Fatalf("top level = %+v, %v", top, err)
	}
	_, err = s.ListDirs(t.Context(), "relative")
	wantCode(t, err, api.CodeFolderMissing)
}

// The README starts Hubs with flags such as --read-only, which config.json does not hold.
// startWith starts a Hub as a terminal does, with options for this run only.
func startWith(t *testing.T, dir string, args ...string) {
	t.Helper()
	_, _, err := hub.StartDetached(t.Context(), dir, hub.SpawnHubOptions{
		ConfigDir: dir, Profile: hub.DefaultProfile, ExtraArgs: append([]string{"--keep-hub"}, args...),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSaveDoesNotMakeTheOptionsOfOneRunPermanent(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	port := onDisk(t, dir).Port
	startWith(t, dir, "--no-secret-shield", "--trust-proxy", "--port", "0")
	overrides := []string{"shieldSecrets", "port", "trustProxy"}
	if st := state(t, s); !slices.Equal(st.StartOverrides, overrides) || string(st.Values["port"]) != strconv.Itoa(st.Port) {
		t.Fatalf("start overrides = %v, want %v; port = %s", st.StartOverrides, overrides, st.Values["port"])
	}

	res := save(t, s, map[string]any{"watchdogReminder": false})
	if cfg := onDisk(t, dir); !cfg.ShieldSecrets || cfg.TrustProxy || cfg.Port != port || cfg.WatchdogReminder {
		t.Fatalf("on disk: shieldSecrets %v, trustProxy %v, port %d, watchdogReminder %v",
			cfg.ShieldSecrets, cfg.TrustProxy, cfg.Port, cfg.WatchdogReminder)
	}
	if st := state(t, s); !slices.Equal(st.StartOverrides, overrides) || string(st.Values["watchdogReminder"]) != "false" {
		t.Fatalf("overrides = %v, watchdogReminder = %s", st.StartOverrides, st.Values["watchdogReminder"])
	}
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil || !onDisk(t, dir).WatchdogReminder {
		t.Fatalf("undo: %v", err)
	}

	// The running value is already off, but saving it would keep it off.
	_, err := s.Save(t.Context(), profile, vals(t, map[string]any{"shieldSecrets": false}), nil)
	if e := wantCode(t, err, api.CodeConfirmationRequired); !slices.Equal(e.Risks, []settings.Risk{settings.RiskSecrets}) {
		t.Fatalf("risks = %v", e.Risks)
	}
	// An undo would have to save the value of one run, so there is none.
	if res := save(t, s, map[string]any{"shieldSecrets": true}); res.UndoID != "" || len(res.Changed) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if st := state(t, s); string(st.Values["shieldSecrets"]) != "true" || slices.Contains(st.StartOverrides, "shieldSecrets") {
		t.Fatalf("shieldSecrets = %s, overrides = %v", st.Values["shieldSecrets"], st.StartOverrides)
	}
}

// serve runs a Hub in this process with another configuration than the saved one, as
// `webjjonku serve --root` does.
func serve(t *testing.T, dir string, change func(*config.Config)) {
	t.Helper()
	cfg := onDisk(t, dir)
	change(cfg)
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Profile: hub.DefaultProfile, Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
}

func TestFoldersOfOneRunDoNotReplaceTheSavedOnes(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	a, b, c, run := realDir(t), realDir(t), realDir(t), realDir(t)
	save(t, s, map[string]any{"roots": []string{a, b}, "activeRoot": a})
	serve(t, dir, func(cfg *config.Config) { cfg.Roots, cfg.ActiveRoot = []string{run}, run })

	check := func(active string, roots ...string) {
		t.Helper()
		st := state(t, s)
		want, _ := json.Marshal(roots)
		main, _ := json.Marshal(active)
		if string(st.Values["roots"]) != string(want) || string(st.Values["activeRoot"]) != string(main) {
			t.Fatalf("shown: %s, main folder %s; want %s, %s", st.Values["roots"], st.Values["activeRoot"], want, main)
		}
		if cfg := onDisk(t, dir); !slices.Equal(cfg.Roots, roots) || cfg.ActiveRoot != active {
			t.Fatalf("on disk: %q, main folder %q; want %q, %q", cfg.Roots, cfg.ActiveRoot, roots, active)
		}
		if f := find(t, st.Folders, run); f.MountID == "" || f.Source != api.SourceRun {
			t.Fatalf("the folder of this run = %+v", f)
		}
	}
	open := func(folder string) bool { return find(t, state(t, s).Folders, folder).MountID != "" }
	check(a, a, b)
	added := save(t, s, map[string]any{"roots": []string{a, b, c}})
	check(a, a, b, c)
	if open(a) || open(b) || !open(c) {
		t.Fatalf("folders = %+v", state(t, s).Folders)
	}
	if _, err := s.Undo(t.Context(), profile, added.UndoID); err != nil {
		t.Fatal(err)
	}
	check(a, a, b)
	save(t, s, map[string]any{"roots": []string{a, b, c}})
	save(t, s, map[string]any{"activeRoot": c})
	check(c, a, b, c)
	save(t, s, map[string]any{"roots": []string{b}, "activeRoot": ""})
	check("", b)
}

// A window that closes ends its folders in every profile, and offers to stop only the
// Hubs that it started.
func TestOwnedNamesFoldersAndHubsOfEveryProfile(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	other := control.New(options(t, dir))
	if err := other.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	newProfile(t, s, "work", true)
	if err := s.StartHub(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	want := []api.Owned{{Profile: "default", Folders: []string{folder}}, {Profile: "work", Hub: true}}
	if got := s.Owned(); !reflect.DeepEqual(got, want) {
		t.Errorf("owned = %+v, want %+v", got, want)
	}
	if err := s.StopHub(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	if got := s.Owned(); !reflect.DeepEqual(got, want[:1]) {
		t.Errorf("after the stop: owned = %+v", got)
	}
}

func TestSavedPortIsPendingAndNotAStartOption(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	save(t, s, map[string]any{"port": freePort(t)})
	if st := state(t, s); !slices.Equal(st.RestartPending, []string{"port"}) || len(st.StartOverrides) != 0 {
		t.Fatalf("pending = %v, overrides = %v", st.RestartPending, st.StartOverrides)
	}
}

func TestRunningHubStaysInControlWithADamagedFile(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	attached, err := s.Attach(t.Context(), profile, folder, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, config.ConfigFileName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := state(t, s)
	if st.Phase != api.PhaseRunning || len(st.Values) == 0 || len(st.Folders) != 1 {
		t.Errorf("phase %s, %d values, %d folders", st.Phase, len(st.Values), len(st.Folders))
	}
	if st.ConfigError == nil || st.ConfigError.Code != api.CodeConfigInvalid {
		t.Errorf("config error = %v", st.ConfigError)
	}
	_, err = s.Save(t.Context(), profile, vals(t, map[string]any{"watchdogReminder": false}), nil)
	wantCode(t, err, api.CodeConfigInvalid)
	wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeConfigInvalid)
	if raw, _ := os.ReadFile(path); string(raw) != "{" {
		t.Errorf("the damaged file was replaced by %d bytes", len(raw))
	}
	if now := state(t, s); now.Phase != api.PhaseRunning || string(now.Values["watchdogReminder"]) != "true" {
		t.Errorf("phase %s, watchdogReminder %s", now.Phase, now.Values["watchdogReminder"])
	}
	if err := s.Detach(t.Context(), profile, attached.MountID); err != nil {
		t.Errorf("Detach: %v", err)
	}
	if err := s.StopHub(t.Context(), profile); err != nil {
		t.Errorf("StopHub: %v", err)
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRestartAsksBeforeItDropsTheLimitsOfTheStartCommand(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	port := freePort(t)
	startWith(t, dir, "--read-only", "--no-shell", "--no-push", "--port", strconv.Itoa(port))
	st := state(t, s)
	want := []string{"allowWrite", "allowShell", "git.allowPush", "port"}
	if !slices.Equal(st.StartOverrides, want) {
		t.Fatalf("start overrides = %v, want %v", st.StartOverrides, want)
	}
	risks := []settings.Risk{settings.RiskWrite, settings.RiskShell, settings.RiskPush}
	if !slices.Equal(st.RestartRisks, risks) {
		t.Fatalf("restart risks = %v, want %v", st.RestartRisks, risks)
	}
	if e := wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeConfirmationRequired); !slices.Equal(e.Risks, risks) {
		t.Fatalf("risks = %v, want %v", e.Risks, risks)
	}
	if now := state(t, s); now.Phase != api.PhaseRunning || now.Port != port || string(now.Values["allowWrite"]) != "false" {
		t.Fatalf("the refused restart changed the hub: %s port %d", now.Phase, now.Port)
	}
	if err := s.RestartHub(t.Context(), profile, risks); err != nil {
		t.Fatal(err)
	}
	if now := state(t, s); len(now.StartOverrides) != 0 || string(now.Values["allowWrite"]) != "true" {
		t.Fatalf("after the confirmed restart: overrides %v, allowWrite %s", now.StartOverrides, now.Values["allowWrite"])
	}
}

func TestSavedFolderIsNotCalledAnotherTerminal(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder := realDir(t)
	save(t, s, map[string]any{"roots": []string{folder}})
	for range 2 { // offline, then running
		if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Source != api.SourceSaved {
			t.Fatalf("%s: folders = %+v", st.Phase, st.Folders)
		}
		if err := s.StartHub(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLanguageChoiceSurvivesANewProcess(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.SetLanguage(t.Context(), "ko"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.SetLanguage(t.Context(), "xx"), api.CodeInvalidValue)
	if st := state(t, control.New(options(t, dir))); st.Language != "ko" {
		t.Fatalf("language = %q", st.Language)
	}
}

func TestTwoStartsAtOnceGiveOneHub(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	other := control.New(options(t, dir))
	var both sync.WaitGroup
	for _, svc := range []*control.Service{s, other} {
		both.Go(func() {
			if err := svc.StartHub(context.Background(), profile); err != nil {
				t.Errorf("StartHub: %v", err)
			}
		})
	}
	both.Wait()
	if st := state(t, s); st.Phase != api.PhaseRunning {
		t.Fatalf("phase = %s", st.Phase)
	}

	// The start that came second must not leave a process that takes the free profile.
	if err := s.StopHub(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, live, _ := lock.ReadLive(dir); live {
			t.Fatal("a second hub started after the stop")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A start with --port 0 leaves another number in the running configuration than the one
// that the Hub listens on.
func TestKeepingThePortOfOneRunNeedsNoRestart(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	startWith(t, dir, "--port", "0")
	port := state(t, s).Port
	save(t, s, map[string]any{"port": port})
	if st := state(t, s); len(st.RestartPending) != 0 || len(st.StartOverrides) != 0 || onDisk(t, dir).Port != port {
		t.Fatalf("pending = %v, overrides = %v, port on disk = %d, want %d", st.RestartPending, st.StartOverrides, onDisk(t, dir).Port, port)
	}
}

// A person chooses the usual port again while the Hub runs on a free one. No Hub of this
// test listens on it.
func TestSavingTheUsualPortNeedsARestart(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	save(t, s, map[string]any{"port": config.DefaultPort})
	startWith(t, dir, "--port", "0")
	if st := state(t, s); string(st.Values["port"]) != strconv.Itoa(st.Port) || len(st.RestartPending) != 0 {
		t.Fatalf("port = %s, want %d; pending = %v", st.Values["port"], st.Port, st.RestartPending)
	}
	res := save(t, s, map[string]any{"port": config.DefaultPort})
	if want := []string{"port"}; !slices.Equal(res.Pending, want) || res.UndoID != "" { // config.json is the same
		t.Fatalf("result = %+v, want %v pending", res, want)
	}
	if st := state(t, s); !slices.Equal(st.RestartPending, res.Pending) || string(st.Values["port"]) != strconv.Itoa(config.DefaultPort) {
		t.Fatalf("pending = %v, port = %s", st.RestartPending, st.Values["port"])
	}
}

// link returns another path to a folder.
func link(t *testing.T, folder string) string {
	t.Helper()
	path := filepath.Join(realDir(t), "link")
	if err := os.Symlink(folder, path); err != nil {
		t.Skipf("this account may not create links: %v", err)
	}
	return path
}

// removeOpen deletes a folder that a Hub has open. After its start, the Hub runs Git there for
// a moment, and Windows deletes no folder in which a program runs.
func removeOpen(t *testing.T, folder string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := os.Remove(folder)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

// The Hub resolves links, so the control panel must see the same folder as the Hub.
func TestSavedFolderBehindALink(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	sub := filepath.Join(folder, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	path := link(t, folder)
	save(t, s, map[string]any{"roots": []string{path}, "activeRoot": sub})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Path != folder || st.Folders[0].Source != api.SourceSaved || st.Folders[0].Saved != path {
		t.Fatalf("folders = %+v", st.Folders)
	}
	other := realDir(t)
	save(t, s, map[string]any{"roots": []string{path, other}})
	save(t, s, map[string]any{"roots": []string{path}})
	if got := onDisk(t, dir).ActiveRoot; got != sub {
		t.Fatalf("main folder = %q, want %q", got, sub)
	}
}

// The Hub must close such a folder too, or apps could use whatever comes to its place.
func TestADeletedFolderBehindALinkLeavesTheList(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder, other := realDir(t), realDir(t)
	shop := filepath.Join(folder, "shop")
	if err := os.Mkdir(shop, 0o755); err != nil {
		t.Fatal(err)
	}
	save(t, s, map[string]any{"roots": []string{filepath.Join(link(t, folder), "shop"), other}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	removeOpen(t, shop)
	if st := state(t, s); len(st.Folders) != 2 {
		t.Fatalf("folders = %+v", st.Folders)
	}
	save(t, s, map[string]any{"roots": []string{other}})
	if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Path != other {
		t.Fatalf("after the folder left the list: %+v", st.Folders)
	}
}

// The person can choose one folder two times, for example with other letter case.
func TestOneFolderIsSavedOnce(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	a, b := realDir(t), realDir(t)
	names := otherNames(t, a)
	if runtime.GOOS == "windows" {
		names = names[1:] // for a Hub too, a junction is a folder of its own
	}
	save(t, s, map[string]any{"roots": append([]string{a, b}, names...)})
	if roots := onDisk(t, dir).Roots; !slices.Equal(roots, []string{a, b}) {
		t.Fatalf("saved folders = %q", roots)
	}
}

func TestSavedFolderInOtherLetterCase(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Skip("this system sees two folders there")
	}
	s, _ := newService(t, nil)
	folder := realDir(t)
	path := strings.ToUpper(folder)
	save(t, s, map[string]any{"roots": []string{path}, "activeRoot": strings.ToLower(folder)})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); len(st.Folders) != 1 || st.Folders[0].Source != api.SourceSaved || st.Folders[0].Saved != path {
		t.Fatalf("folders = %+v", st.Folders)
	}
}

func TestMainFolderLeavesWithItsSavedFolder(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	a, b := realDir(t), realDir(t)
	save(t, s, map[string]any{"roots": []string{a, b}, "activeRoot": a})
	res := save(t, s, map[string]any{"roots": []string{b}})
	if cfg := onDisk(t, dir); !slices.Equal(cfg.Roots, []string{b}) || cfg.ActiveRoot != "" {
		t.Fatalf("on disk: %q, main folder %q", cfg.Roots, cfg.ActiveRoot)
	}
	if !slices.Equal(res.Changed, []string{"roots", "activeRoot"}) {
		t.Fatalf("changed = %v", res.Changed)
	}
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil || onDisk(t, dir).ActiveRoot != a {
		t.Fatalf("undo: %v, main folder %q", err, onDisk(t, dir).ActiveRoot)
	}
}

// waitForTunnel polls the state until the outside connection reports something.
func waitForTunnel(t *testing.T, s *control.Service) api.State {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if st := state(t, s); st.Tunnel.State != "" {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatal("the outside connection reports nothing")
		}
	}
}

func TestStateTellsIfTheRelayConnects(t *testing.T) {
	t.Parallel()
	const token = "relay-shared-secret-token-12345"
	logger := zerolog.Nop()
	srv, err := relay.NewServer(relay.ServerConfig{Token: token, Logger: &logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	web := httptest.NewServer(srv.Handler())
	t.Cleanup(web.Close)

	for name, c := range map[string]struct {
		path      string
		token     string
		state     string
		connected bool
	}{
		"accepted": {"", token, "ready", true},
		"rejected": {"", "wrong-" + token, "disconnected", false},
		"unusable": {"/a//b", token, "failed", false}, // the Hub cannot even begin with this address
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newService(t, nil)
			save(t, s, map[string]any{"relay.url": web.URL + c.path, "relay.token": c.token}, settings.RiskRelay)
			if err := s.StartHub(t.Context(), profile); err != nil {
				t.Fatal(err)
			}
			got := waitForTunnel(t, s).Tunnel
			if got.State != c.state || got.Connected != c.connected || !strings.HasPrefix(got.Relay, web.URL) || (got.Problem != "") == c.connected {
				t.Fatalf("tunnel = %+v", got)
			}
		})
	}
}

func TestFailuresHoldEverythingThatTheCommandShows(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	store, err := failure.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := store.Record(failure.Input{
		Time: time.Now(), Version: "v1", Class: failure.ClassPanic, Component: "hub", Tool: "edit", CallID: "call", ChatID: "chat",
		Error: "it broke", Detail: "more", Args: `{"path":"a"}`,
		Stack: []failure.Frame{{Function: "main.run", File: "main.go", Line: 7}},
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := s.Failures(t.Context(), profile, "")
	want := api.Failure{
		ID: rec.ID, Time: rec.Time, Class: "panic", Component: "hub", Tool: "edit", CallID: "call", ChatID: "chat",
		Version: "v1", System: rec.OS + "/" + rec.Arch, Fingerprint: rec.Fingerprint,
		Message: "it broke", Detail: "more", Args: rec.Args, Stack: []string{"main.run (" + rec.Stack[0].File + ":7)"},
	}
	if err != nil || len(got) != 1 || !got[0].Time.Equal(want.Time) {
		t.Fatalf("failures = %+v, %v", got, err)
	}
	got[0].Time = want.Time
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("failure = %+v, want %+v", got[0], want)
	}
}

// `webjjonku up` warns about this when it attaches a folder.
func TestFolderTellsIfItsGitEmailBlocksCommits(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder := realDir(t)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "me@example.com"}} {
		if out, err := exec.Command("git", append([]string{"-C", folder}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		allowed []string
		blocked bool
	}{{[]string{"*@company.com"}, true}, {[]string{"me@example.com"}, false}, {[]string{}, false}} {
		save(t, s, map[string]any{"git.allowedGitEmails": c.allowed})
		st := state(t, s)
		if len(st.Folders) != 1 || st.Folders[0].CommitsBlocked != c.blocked || st.Folders[0].GitEmail != "me@example.com" {
			t.Errorf("allowed %q: folders = %+v", c.allowed, st.Folders)
		}
		if st.PID == 0 {
			t.Error("no process number")
		}
	}
}
