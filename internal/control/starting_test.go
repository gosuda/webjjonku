package control

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
)

// startingHub holds the profile as the Hub of another program that starts now: it has read
// the settings and the keys, and it answers only after a moment. It returns what it is asked
// to change.
func startingHub(t *testing.T, dir string, port int) <-chan hub.Request {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held, err := lock.Acquire(dir, lock.InstanceInfo{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	started, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	asked := make(chan hub.Request, 10)
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = held.Update(lock.InstanceInfo{IPCNetwork: "tcp", IPCAddress: ln.Addr().String()})
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req hub.Request
			_ = json.NewDecoder(conn).Decode(&req)
			if req.Action != hub.ActionStatus {
				asked <- req
			}
			st := hub.Status{Port: port, Config: started, AcceptsSettings: true}
			_ = json.NewEncoder(conn).Encode(map[string]any{"type": "ok", "status": st})
			_ = conn.Close()
		}
	}()
	return asked
}

func serviceIn(t *testing.T) (*Service, string, int) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	s := New(Options{BaseConfigDir: dir})
	t.Cleanup(func() { _ = s.Close() })
	return s, dir, cfg.Port
}

func TestAChangeReachesAHubThatStarts(t *testing.T) {
	t.Parallel()
	changes := map[string]struct {
		do   func(*Service) error
		want string
	}{
		"keys":     {func(s *Service) error { return s.RotateKeys(t.Context(), "") }, hub.ActionRotateKeys},
		"sign-ins": {func(s *Service) error { return s.RevokeTokens(t.Context(), "") }, hub.ActionRevokeAll},
		"settings": {func(s *Service) error {
			_, err := s.Save(t.Context(), "", map[string]json.RawMessage{"allowShell": json.RawMessage("false")}, nil)
			return err
		}, hub.ActionConfigPatch},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, dir, port := serviceIn(t)
			asked := startingHub(t, dir, port)
			if err := change.do(s); err != nil {
				t.Fatal(err)
			}
			select {
			case req := <-asked:
				if req.Action != change.want {
					t.Errorf("the Hub got %q, want %q", req.Action, change.want)
				}
			default:
				t.Error("the change is reported as done, and the Hub does not have it")
			}
		})
	}
}

// The Hub can also start between the look for one and the change of the file.
func TestAHubThatStartsDuringAChangeOfTheKeysGetsItToo(t *testing.T) {
	t.Parallel()
	s, dir, port := serviceIn(t)
	p, err := s.profile("")
	if err != nil {
		t.Fatal(err)
	}
	cfg, st, err := p.config(t.Context())
	if err != nil || st != nil {
		t.Fatalf("status = %+v, err = %v", st, err)
	}
	var asked <-chan hub.Request
	err = p.changeAuth(t.Context(), cfg, st, func(*auth.Engine) error {
		asked = startingHub(t, dir, port)
		return nil
	}, hub.SendRotateKeys)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	default:
		t.Error("the Hub keeps the keys that it read before")
	}
}

// delay lets some folders give no answer until the end of the test. The others are there, and
// the time does not depend on the disk of this computer.
func delay(t *testing.T, s *Service, late func(path string) bool) {
	there, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, end := stat, make(chan struct{})
	stat = func(path string) (os.FileInfo, error) {
		if late(path) {
			<-end
		}
		return there, nil
	}
	t.Cleanup(func() {
		close(end)
		for waits := true; waits; time.Sleep(time.Millisecond) { // the last look still uses stat
			s.mu.Lock()
			waits = len(s.looks) > 0
			s.mu.Unlock()
		}
		stat = real
	})
}

// A network drive that is away answers after a long time or never. The panel asks for the
// state every second, and it shows the folders of every profile.
func TestAFolderThatDoesNotAnswerDelaysNoState(t *testing.T) {
	s, dir, _ := serviceIn(t)
	near, far := t.TempDir(), filepath.Join(t.TempDir(), "far")
	cfg := config.Default()
	cfg.Roots = []string{near, far}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	looks := make(chan string, 100)
	delay(t, s, func(path string) bool { looks <- path; return path == far })
	for range 3 {
		begin := time.Now()
		st, err := s.State(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took > firstTime+time.Second {
			t.Fatalf("the state took %s", took)
		}
		missing := map[string]bool{}
		for _, f := range st.Folders {
			missing[f.Path] = f.Missing
		}
		if missing[near] || !missing[far] {
			t.Fatalf("missing = %v", missing)
		}
	}
	var far1 int
	for len(looks) > 0 {
		if <-looks == far {
			far1++
		}
	}
	if far1 != 1 {
		t.Errorf("%d looks wait for the folder, want 1", far1)
	}
}

// The time for all folders can be over because of one of them.
func TestALateQuestionStillGetsTheAnswerOfAFolder(t *testing.T) {
	t.Parallel()
	l := &look{until: time.Now().Add(-time.Hour), done: make(chan struct{}), now: answer{"/shop", true, time.Now()}}
	close(l.done)
	for range 50 {
		if target, exists := l.result("/link"); target != "/shop" || !exists {
			t.Fatalf("target %q, exists %v", target, exists)
		}
	}
}

// On a busy computer each folder can need more time. It is not gone then.
func TestAFolderThatAnsweredAMomentAgoIsNotMissing(t *testing.T) {
	s, dir, _ := serviceIn(t)
	folder := t.TempDir()
	cfg := config.Default()
	cfg.Roots = []string{folder}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	missing := func() bool {
		t.Helper()
		st, err := s.State(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return st.Folders[0].Missing
	}
	<-s.look(folder).done
	delay(t, s, func(string) bool { return true })
	if missing() {
		t.Error("a folder that is slow now counts as missing")
	}
	s.looks[folder].last.at = time.Now().Add(-2 * answerAge)
	if !missing() {
		t.Error("a folder without an answer for a long time counts as there")
	}
}

// Nobody asked for a while. The folder gets the time of a first answer then.
func TestAnOldAnswerDoesNotShortenTheWait(t *testing.T) {
	s, _, _ := serviceIn(t)
	folder := t.TempDir()
	<-s.look(folder).done
	s.answers[folder] = answer{folder, true, time.Now().Add(-2 * answerAge)}
	delay(t, s, func(string) bool { time.Sleep(lookTime + 300*time.Millisecond); return false })
	if _, exists := s.look(folder).result(folder); !exists {
		t.Error("a folder that is there counts as missing")
	}
}

// A person can choose a folder from the list, or type its path with spaces around it.
func TestTheListOpensAFolderWithASpaceAtTheEnd(t *testing.T) {
	t.Parallel()
	s, _, _ := serviceIn(t)
	named := filepath.Join(t.TempDir(), "photos\u3000")
	if err := os.Mkdir(named, 0o700); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{named: named, " " + filepath.Dir(named) + " ": filepath.Dir(named)} {
		if l, err := s.ListDirs(t.Context(), in); err != nil || l.Path != want {
			t.Errorf("%q leads to %q (%v)", in, l.Path, err)
		}
	}
}

// Every page of the panel shows all profiles, so a Hub that hangs must not stop the others.
func TestASilentHubDelaysNoOtherProfile(t *testing.T) {
	t.Parallel()
	s, _, _ := serviceIn(t)
	if err := s.CreateProfile(t.Context(), "work", false); err != nil {
		t.Fatal(err)
	}
	p, err := s.profile("work")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0") // nobody answers there
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held, err := lock.Acquire(p.dir, lock.InstanceInfo{IPCNetwork: "tcp", IPCAddress: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	begin := time.Now()
	if _, err := s.State(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 4*time.Second {
		t.Errorf("the state of another profile took %s", took)
	}
}
