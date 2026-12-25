package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/settings"
)

func find(t *testing.T, folders []api.Folder, path string) api.Folder {
	t.Helper()
	i := slices.IndexFunc(folders, func(f api.Folder) bool { return f.Path == path })
	if i < 0 {
		t.Fatalf("%q is not in %+v", path, folders)
	}
	return folders[i]
}

// A person who adds a folder uses it at once, also after this program ends.
func TestASavedFolderIsReadyAtOnceAndStays(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	first, second := realDir(t), realDir(t)
	save(t, s, map[string]any{"roots": []string{first}})
	if f := find(t, state(t, s).Folders, first); f.MountID != "" || f.Source != api.SourceSaved {
		t.Fatalf("offline: %+v", f)
	}
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	res := save(t, s, map[string]any{"roots": []string{first, second}})
	if len(res.Pending) != 0 {
		t.Fatalf("pending = %v", res.Pending)
	}
	if owned := s.Owned(); len(owned) != 1 || len(owned[0].Folders) != 0 {
		t.Fatalf("this program would take away: %+v", owned)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil || len(st.Mounts) != 2 {
		t.Fatalf("open after the program ended: %+v, err = %v", st.Mounts, err)
	}
	save(t, s, map[string]any{"roots": []string{second}})
	if folders := state(t, s).Folders; len(folders) != 1 || folders[0].MountID == "" {
		t.Fatalf("folders = %+v", folders)
	}
}

func TestAFolderThatTheHubRefusesIsNotSaved(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	for range 2 { // offline, then running
		_, err := s.Save(t.Context(), profile, vals(t, map[string]any{"roots": []string{filepath.Join(dir, "missing")}}), nil)
		if e := wantCode(t, err, api.CodeFolderMissing); e.Field != "roots" {
			t.Fatalf("field = %q", e.Field)
		}
		if got := onDisk(t, dir).Roots; len(got) != 0 {
			t.Fatalf("saved: %q", got)
		}
		if err := s.StartHub(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
	}
}

// The first page shows every project of this computer, with its path and status.
func TestStateShowsTheFoldersOfEveryProfile(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	a, b, gone := realDir(t), realDir(t), filepath.Join(realDir(t), "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	newProfile(t, s, "work", true)
	save(t, s, map[string]any{"roots": []string{a, gone}})
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(t.Context(), "work", vals(t, map[string]any{"roots": []string{b}}), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.StartHub(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopHub(t.Context(), "work") })

	for _, shown := range []string{"default", "work"} {
		st, err := s.State(t.Context(), shown)
		if err != nil || len(st.Profiles) != 2 {
			t.Fatalf("%d profiles, err = %v", len(st.Profiles), err)
		}
		home, work := st.Profiles[0], st.Profiles[1]
		if home.Running || !home.Write || !home.Shell || !home.Push {
			t.Errorf("%s shown: default = %+v", shown, home)
		}
		if !work.Running || work.Write || work.Shell || work.Push {
			t.Errorf("%s shown: work = %+v", shown, work)
		}
		if f := find(t, home.Folders, a); f.MountID != "" || f.Missing {
			t.Errorf("%s shown: %+v", shown, f)
		}
		if f := find(t, home.Folders, gone); !f.Missing {
			t.Errorf("%s shown: a folder that is gone looks fine: %+v", shown, f)
		}
		if f := find(t, work.Folders, b); f.MountID == "" {
			t.Errorf("%s shown: %+v", shown, f)
		}
	}
}

func TestSavedFolderTellsIfItsGitEmailBlocksCommits(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder := realDir(t)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "me@example.com"}} {
		if out, err := exec.Command("git", append([]string{"-C", folder}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	save(t, s, map[string]any{"roots": []string{folder}, "git.allowedGitEmails": []string{"*@company.com"}})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		f := find(t, state(t, s).Folders, folder)
		if f.GitEmail == "me@example.com" && f.CommitsBlocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("folder = %+v", f)
		}
	}
}

// While a terminal has a folder open, the Hub commits there with the email of the terminal,
// and not with the one that this program finds.
func TestAFolderShowsTheEmailOfItsTerminal(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ saved, email string }{
		{"never", ""}, {"never", "me@example.com"},
		{"before", ""}, {"before", "me@example.com"},
		{"after", ""}, {"after", "me@example.com"},
	} {
		t.Run(c.saved+" "+c.email, func(t *testing.T) {
			t.Parallel()
			s, dir := newService(t, nil)
			folder := repository(t)
			if out, err := exec.CommandContext(t.Context(), "git", "-C", folder, "config", "user.email", "me@company.com").CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			save(t, s, map[string]any{"git.allowedGitEmails": []string{"*@company.com"}})
			if c.saved == "before" {
				save(t, s, map[string]any{"roots": []string{folder}})
			}
			if err := s.StartHub(t.Context(), profile); err != nil {
				t.Fatal(err)
			}
			sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: folder, GitEmail: c.email})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			if c.saved == "after" {
				save(t, s, map[string]any{"roots": []string{folder}})
			}
			for _, f := range state(t, s).Folders {
				if f.GitEmail != c.email || !f.CommitsBlocked {
					t.Errorf("folder = %+v", f)
				}
			}
		})
	}
}

func TestChosenHubsStartWithTheProgram(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	newProfile(t, s, "work", false)
	if err := s.SetLanguage(t.Context(), "ko"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work"} {
		if err := s.SetAutoStart(t.Context(), name, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetAutoStart(t.Context(), "work", false); err != nil {
		t.Fatal(err)
	}
	_, workDir := onDisk(t, dir), filepath.Join(dir, "profiles", "work")

	next := control.New(options(t, dir))
	next.StartChosen(t.Context())
	st := state(t, next)
	if st.Phase != api.PhaseRunning || !st.AutoStart || st.Language != "ko" {
		t.Fatalf("phase %s, auto start %v, language %q", st.Phase, st.AutoStart, st.Language)
	}
	if _, live, _ := lock.ReadLive(workDir); live {
		t.Fatal("a profile that was not chosen runs")
	}
}

// A person who saves a folder wants to work in it after each start, without one more choice.
func TestTheFirstSavedFolderIsReadyAfterEachStartOfTheProgram(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	starts := func() bool { return state(t, s).AutoStart }
	if starts() {
		t.Fatal("a new profile starts with the program")
	}
	res := save(t, s, map[string]any{"allowShell": true})
	if starts() {
		t.Fatal("another setting starts the Hub with the program")
	}
	res = save(t, s, map[string]any{"roots": []string{folder}})
	if !starts() {
		t.Fatal("the saved folder does not open with the program")
	}
	next := control.New(options(t, dir))
	next.StartChosen(t.Context())
	if st := state(t, next); st.Phase != api.PhaseRunning || len(st.Folders) != 1 || st.Folders[0].MountID == "" {
		t.Fatalf("phase %s, folders %+v", st.Phase, st.Folders)
	}

	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	if starts() {
		t.Fatal("an undone folder still starts the Hub with the program")
	}
	save(t, s, map[string]any{"roots": []string{folder}})
	if !starts() {
		t.Fatal("the folder does not open with the program after an undo")
	}

	// The choice of the person wins.
	if err := s.SetAutoStart(t.Context(), profile, false); err != nil {
		t.Fatal(err)
	}
	save(t, s, map[string]any{"roots": []string{folder, realDir(t)}})
	if starts() {
		t.Fatal("a second folder turned the switch on again")
	}
}

func TestAnUndoKeepsALaterOff(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	first := save(t, s, map[string]any{"roots": []string{folder}})
	if err := s.SetAutoStart(t.Context(), profile, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Undo(t.Context(), profile, first.UndoID); err != nil {
		t.Fatal(err)
	}
	if on, chosen := readPanelFile(t, dir).AutoStart["default"]; on || !chosen {
		t.Fatalf("after the undo: on %v, chosen %v", on, chosen)
	}
	save(t, s, map[string]any{"roots": []string{folder}})
	if state(t, s).AutoStart {
		t.Fatal("the next folder turned the switch on again")
	}
}

func TestAFailedStartWithTheProgramIsShown(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.SetAutoStart(t.Context(), profile, true); err != nil {
		t.Fatal(err)
	}
	cfg := onDisk(t, dir)
	cfg.Roots = []string{filepath.Join(dir, "missing")}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	s.StartChosen(t.Context())
	if st := state(t, s); st.StartProblem == nil || st.StartProblem.Code != api.CodeFolderMissing {
		t.Fatalf("problem = %v", st.StartProblem)
	}
	save(t, s, map[string]any{"roots": []string{}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); st.StartProblem != nil {
		t.Fatalf("problem = %v", st.StartProblem)
	}
}

// A message about a failed start goes away after a moment, and the person still needs the
// reason then. It ends when the person corrects a setting or when a Hub runs.
func TestTheReasonOfAFailedStartStays(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	cfg := onDisk(t, dir)
	cfg.Roots = []string{filepath.Join(dir, "missing")}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.StartHub(t.Context(), profile), api.CodeFolderMissing)
	if st := state(t, s); st.StartProblem == nil || st.StartProblem.Code != api.CodeFolderMissing {
		t.Fatalf("after a failed start: problem = %v", st.StartProblem)
	}
	save(t, s, map[string]any{"roots": []string{}})
	if st := state(t, s); st.StartProblem != nil {
		t.Fatalf("after the correction: problem = %v", st.StartProblem)
	}

	gone := filepath.Join(realDir(t), "gone")
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	res := save(t, s, map[string]any{"roots": []string{gone}})
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.StartHub(t.Context(), profile), api.CodeFolderMissing)
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); st.StartProblem != nil {
		t.Fatalf("after an undo of the reason: problem = %v", st.StartProblem)
	}

	cfg = onDisk(t, dir)
	cfg.Roots = []string{filepath.Join(dir, "missing")}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.StartHub(t.Context(), profile), api.CodeFolderMissing)
	cfg.Roots = nil
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	startWith(t, dir, "--keep-hub")
	if st := state(t, s); st.Phase != api.PhaseRunning {
		t.Fatalf("phase = %s", st.Phase)
	}
	if err := hub.SendShutdown(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	waitForState(t, s, func(st api.State) bool { return st.Phase == api.PhaseOffline })
	if st := state(t, s); st.StartProblem != nil {
		t.Fatalf("after another start: problem = %v", st.StartProblem)
	}
}

// The program and a second click also start a Hub that runs already. A folder that was
// deleted in the meantime is no reason to report a failed start.
func TestStartingARunningHubSucceeds(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := filepath.Join(realDir(t), "gone")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	save(t, s, map[string]any{"roots": []string{folder}}) // the Hub then starts with the program
	serve(t, dir, func(cfg *config.Config) { cfg.Roots = nil })
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	s.StartChosen(t.Context())
	if st := state(t, s); st.StartProblem != nil || st.Phase != api.PhaseRunning {
		t.Fatalf("phase %s, problem %v", st.Phase, st.StartProblem)
	}
	if owned := s.Owned(); len(owned) != 0 {
		t.Fatalf("this program did not start the Hub: %+v", owned)
	}
}

// Attaching a folder that is open already must not show it to the apps twice. A terminal
// can have it open too: when it ends, a folder that was saved in the meantime stays.
func TestAttachingAnOpenFolderKeepsOneEntry(t *testing.T) {
	t.Parallel()
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal %t", terminal), func(t *testing.T) {
			t.Parallel()
			s, dir := newService(t, nil)
			folder := realDir(t)
			if terminal {
				if err := s.StartHub(t.Context(), profile); err != nil {
					t.Fatal(err)
				}
				sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: folder})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sess.Close() })
			}
			save(t, s, map[string]any{"roots": []string{folder}})
			got, err := s.Attach(t.Context(), profile, folder, "", nil)
			if err != nil || got.Source != api.SourceSaved {
				t.Fatalf("%+v, err = %v", got, err)
			}
			if folders := state(t, s).Folders; len(folders) != 1 {
				t.Fatalf("folders = %+v", folders)
			}
		})
	}
}

// Keeping a folder that this program attached gives it to the Hub, in the same entry.
func TestAnAttachedFolderCanStay(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "shop", nil); err != nil {
		t.Fatal(err)
	}
	check := func(alias string) {
		t.Helper()
		folders := state(t, s).Folders
		if len(folders) != 1 || folders[0].Source != api.SourceSaved || folders[0].MountID == "" || folders[0].Alias != alias {
			t.Fatalf("folders = %+v", folders)
		}
		if owned := s.Owned(); len(owned) != 1 || len(owned[0].Folders) != 0 {
			t.Fatalf("this program would take away: %+v", owned)
		}
	}
	save(t, s, map[string]any{"roots": []string{folder}})
	check("shop")

	// Off the list, it closes also for this program. Undo brings it back.
	res := save(t, s, map[string]any{"roots": []string{}})
	if folders := state(t, s).Folders; len(folders) != 0 {
		t.Fatalf("folders = %+v", folders)
	}
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	check(filepath.Base(folder))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := hub.QueryStatus(t.Context(), dir); err != nil || len(st.Mounts) != 1 {
		t.Fatalf("open after the program ended: %+v, err = %v", st, err)
	}
}

// otherNames returns other ways to write the path of a folder.
func otherNames(t *testing.T, folder string) []string {
	t.Helper()
	link := filepath.Join(realDir(t), "link")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(folder, link); err != nil {
			t.Fatal(err)
		}
		return []string{link}
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, folder).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return []string{link, strings.ToUpper(folder), folder + `\`}
}

// One wrong click in a folder dialog must not show every private file to the apps.
func TestTheWholePersonalFolderNeedsAConfirmation(t *testing.T) {
	parent := realDir(t)
	home := filepath.Join(parent, "me")
	project := filepath.Join(home, "shop")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	s, dir := newService(t, nil)
	roots := func(folder string) map[string]json.RawMessage {
		return vals(t, map[string]any{"roots": []string{folder}})
	}
	for _, folder := range append(otherNames(t, home), home, parent) {
		_, err := s.Save(t.Context(), profile, roots(folder), nil)
		if e := wantCode(t, err, api.CodeConfirmationRequired); !slices.Equal(e.Risks, []settings.Risk{"home"}) {
			t.Errorf("save %s: risks %v", folder, e.Risks)
		}
		_, err = s.Attach(t.Context(), profile, folder, "", nil)
		if e := wantCode(t, err, api.CodeConfirmationRequired); !slices.Equal(e.Risks, []settings.Risk{"home"}) {
			t.Errorf("open %s: risks %v", folder, e.Risks)
		}
	}
	if _, live, _ := lock.ReadLive(dir); live || len(onDisk(t, dir).Roots) != 0 {
		t.Error("something changed before the answer")
	}
	if _, err := s.Save(t.Context(), profile, roots(project), nil); err != nil {
		t.Errorf("the folder of one project: %v", err)
	}
	if _, err := s.Save(t.Context(), profile, roots(home), []settings.Risk{"home"}); err != nil {
		t.Errorf("after the answer: %v", err)
	}
	if _, err := s.Save(t.Context(), profile, vals(t, map[string]any{"roots": []string{home, project}}), nil); err != nil {
		t.Errorf("another folder brings the question back: %v", err)
	}
}

// The control panel looks at every profile again and again. That must not stop a Hub that
// a terminal starts at the same moment.
func TestLookingAtAnIdleProfileDoesNotTakeItsLock(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if h, err := lock.Acquire(dir, lock.InstanceInfo{}); err != nil {
		t.Fatal(err)
	} else if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	var looks atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = s.State(t.Context(), profile)
				looks.Add(1)
			}
		}
	})
	for range 60 {
		for from := looks.Load(); looks.Load() < from+2; { // the last look at a used lock is over
			time.Sleep(time.Millisecond)
		}
		h, err := lock.Acquire(dir, lock.InstanceInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Release(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAChoiceIsNeverHalfWritten(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	if err := s.SetLanguage(t.Context(), "ko"); err != nil {
		t.Fatal(err)
	}
	other := control.New(options(t, dir))
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 300 && err == nil; i++ {
			err = other.SetAutoStart(context.Background(), profile, i%2 == 0)
		}
		done <- err
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
			if got := state(t, s).Language; got != "ko" {
				t.Fatalf("language = %q", got)
			}
		}
	}
}

// Each change reads the file again, so a window that is open for a long time does not
// bring back the choices that it saw at its start.
func TestTwoWindowsKeepEachOthersChoices(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	newProfile(t, s, "work", false)
	if err := s.SetAutoStart(t.Context(), "work", true); err != nil {
		t.Fatal(err)
	}
	if st := state(t, s); st.AutoStart {
		t.Fatal("the profile has a choice already")
	}

	other := control.New(options(t, dir))
	save(t, other, map[string]any{"roots": []string{realDir(t)}})
	if err := other.SetAutoStart(t.Context(), "work", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLanguage(t.Context(), "ko"); err != nil {
		t.Fatal(err)
	}

	want := panelFile{Language: "ko", AutoStart: map[string]bool{"default": true, "work": false}}
	if got := readPanelFile(t, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("choices = %+v, want %+v", got, want)
	}
}

func TestChoicesAtTheSameTimeAreAllKept(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	want := panelFile{Language: "ko", AutoStart: map[string]bool{}}
	errs := make(chan error)
	for i := range 20 {
		name := fmt.Sprintf("p%d", i)
		want.AutoStart[name] = i%2 == 0
		go func() { errs <- s.SetAutoStart(context.Background(), name, i%2 == 0) }()
	}
	go func() { errs <- s.SetLanguage(context.Background(), "ko") }()
	for range 21 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := readPanelFile(t, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("choices = %+v, want %+v", got, want)
	}
}

type panelFile struct {
	Language  string          `json:"language"`
	AutoStart map[string]bool `json:"autoStart"`
}

func readPanelFile(t *testing.T, dir string) (f panelFile) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "gui.json"))
	if err == nil {
		err = json.Unmarshal(data, &f)
	}
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Moving an attached folder to the Hub must not close it when the save fails.
func TestAnAttachedFolderSurvivesAFailedSave(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to replace a read-only file")
	}
	s, dir := newService(t, nil)
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "shop", nil); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, config.ConfigFileName)
	if err := os.Chmod(file, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o600) })
	if _, err := s.Save(t.Context(), profile, vals(t, map[string]any{"roots": []string{folder}}), nil); err == nil {
		t.Fatal("the save did not fail")
	}
	if f := find(t, state(t, s).Folders, folder); f.MountID == "" || f.Source != api.SourceMine || f.Alias != "shop" {
		t.Fatalf("folder = %+v", f)
	}
}

// slowGit gives the Hubs of this test a git that needs a minute to read the files of a
// large repository.
func slowGit(t *testing.T) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), program, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func repository(t *testing.T) string {
	t.Helper()
	dir := realDir(t)
	if out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return dir
}

func TestClosingWaitsForNoSlowGit(t *testing.T) {
	folder := repository(t)
	slowGit(t)
	s, _ := newService(t, func(o *control.Options) {
		o.Environ = func() []string { return append(os.Environ(), "SLOW_GIT=1") }
	})
	save(t, s, map[string]any{"roots": []string{folder}})
	state(t, s) // asks for the Git email of the folder
	before := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(before); took > 5*time.Second {
		t.Fatalf("Close took %s", took)
	}
}

// While a folder opens, the profile takes no other change.
func TestOpeningAFolderWaitsForNoSlowGit(t *testing.T) {
	folder := repository(t)
	slowGit(t)
	s, _ := newService(t, func(o *control.Options) {
		o.Environ = func() []string { return append(os.Environ(), "SLOW_GIT=1") }
	})
	save(t, s, map[string]any{"git.allowedGitEmails": []string{"*@company.com"}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(before); took > 10*time.Second {
		t.Fatalf("Attach took %s", took)
	}
	if f := find(t, state(t, s).Folders, folder); f.CommitsBlocked {
		t.Fatalf("git did not answer yet, and the state says that commits are blocked: %+v", f)
	}
}

func TestALargeRepositoryDelaysNoStartAndNoSave(t *testing.T) {
	first, second := repository(t), repository(t)
	slowGit(t)
	s, _ := newService(t, nil)
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	// Each of these fails at its own limit, which is shorter than this git.
	save(t, s, map[string]any{"roots": []string{first}})
	save(t, s, map[string]any{"roots": []string{first, second}, "activeRoot": second})
	if err := s.RestartHub(t.Context(), profile, nil); err != nil {
		t.Fatal(err)
	}
	if f := find(t, state(t, s).Folders, second); f.MountID == "" {
		t.Fatalf("folder = %+v", f)
	}
}

// Undo returns to the state just before the save, so the folder is a folder of this
// program again.
func TestUndoLeavesAnAttachedFolderOpen(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder := realDir(t)
	if _, err := s.Attach(t.Context(), profile, folder, "shop", nil); err != nil {
		t.Fatal(err)
	}
	res := save(t, s, map[string]any{"roots": []string{folder}})
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	folders := state(t, s).Folders
	if len(folders) != 1 || folders[0].MountID == "" || folders[0].Source != api.SourceMine || folders[0].Alias != "shop" {
		t.Fatalf("folders = %+v", folders)
	}
}

// A saved folder that the start command also opened stays open when it leaves the list.
func TestAFolderOfTheStartCommandCanBeSavedAndRemoved(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	run := realDir(t)
	serve(t, dir, func(cfg *config.Config) { cfg.Roots, cfg.ActiveRoot = []string{run}, run })
	check := func(source api.Source, saved string) {
		t.Helper()
		if f := find(t, state(t, s).Folders, run); f.MountID == "" || f.Source != source || f.Saved != saved {
			t.Fatalf("folder = %+v, want source %s, saved %q", f, source, saved)
		}
	}
	check(api.SourceRun, "")
	added := save(t, s, map[string]any{"roots": []string{run}})
	check(api.SourceSaved, run)
	if _, err := s.Undo(t.Context(), profile, added.UndoID); err != nil {
		t.Fatal(err)
	}
	check(api.SourceRun, "")
	save(t, s, map[string]any{"roots": []string{run}})
	save(t, s, map[string]any{"roots": []string{}})
	check(api.SourceRun, "")
}

// `webjjonku up` starts a Hub that stops after its last terminal. The question at the end
// of this program must say that, and a folder that is saved now stays.
func TestAHubOfATerminalEndsWithTheLastFolder(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	start := func() {
		t.Helper()
		if _, _, err := hub.StartDetached(t.Context(), dir, hub.SpawnHubOptions{ConfigDir: dir, Profile: hub.DefaultProfile}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	start()
	if owned := s.Owned(); len(owned) != 1 || owned[0].Hub || !owned[0].Ends {
		t.Fatalf("owned = %+v", owned)
	}
	save(t, s, map[string]any{"roots": []string{folder}})
	if owned := s.Owned(); len(owned) != 0 {
		t.Fatalf("owned = %+v", owned)
	}
	time.Sleep(6 * time.Second) // a Hub without terminals stops after five
	if f := find(t, state(t, s).Folders, folder); f.MountID == "" {
		t.Fatalf("folder = %+v", f)
	}
}

// Another terminal keeps its folder open until it ends, and the page must not say that the
// folder is gone.
func TestAFolderOffTheListStaysWithItsTerminal(t *testing.T) {
	t.Parallel()
	for name, savedFirst := range map[string]bool{"opened before the save": false, "opened after the save": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, dir := newService(t, nil)
			folder := realDir(t)
			if err := s.StartHub(t.Context(), profile); err != nil {
				t.Fatal(err)
			}
			if savedFirst {
				save(t, s, map[string]any{"roots": []string{folder}})
			}
			terminal, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: folder})
			if err != nil {
				t.Fatal(err)
			}
			if !savedFirst {
				save(t, s, map[string]any{"roots": []string{folder}})
			}
			if f := find(t, state(t, s).Folders, folder); f.Source != api.SourceSaved {
				t.Fatalf("on the list: %+v", f)
			}
			save(t, s, map[string]any{"roots": []string{}})
			if all := state(t, s).Folders; len(all) != 1 || all[0].MountID == "" || all[0].Source != api.SourceOther || all[0].Saved != "" {
				t.Fatalf("off the list: %+v", all)
			}
			if err := terminal.Close(); err != nil {
				t.Fatal(err)
			}
			waitForState(t, s, func(st api.State) bool { return len(st.Folders) == 0 })
		})
	}
}

// The start command left a saved folder out, so it closes with the window that opens it.
func TestAFolderThatThisRunLeftOutClosesWithTheProgram(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder, run := realDir(t), realDir(t)
	save(t, s, map[string]any{"roots": []string{folder}})
	serve(t, dir, func(cfg *config.Config) { cfg.Roots, cfg.ActiveRoot = []string{run}, run })
	if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
		t.Fatal(err)
	}
	if f := find(t, state(t, s).Folders, folder); f.Source != api.SourceMine || f.Saved != folder {
		t.Errorf("folder = %+v", f)
	}
	if owned := s.Owned(); len(owned) != 1 || !slices.Equal(owned[0].Folders, []string{folder}) {
		t.Errorf("the question at the end names %+v", owned)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if st, err := hub.QueryStatus(t.Context(), dir); err != nil {
			t.Fatal(err)
		} else if len(st.Mounts) == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the folder is still open")
		}
	}
}

// worksIn checks where a chat without a folder of its own writes and runs commands.
func worksIn(t *testing.T, dir, folder string) {
	t.Helper()
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: st.MagicURL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for file, call := range map[string]*mcp.CallToolParams{
		"written.txt": {Name: "write_file", Arguments: map[string]any{"path": "written.txt", "content": "x"}},
		"made.txt":    {Name: "exec_command", Arguments: map[string]any{"cmd": "echo x> made.txt"}},
	} {
		if res, err := session.CallTool(t.Context(), call); err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", call.Name, err, res)
		}
		if err := os.Remove(filepath.Join(folder, file)); err != nil {
			t.Fatalf("%s worked in another folder: %v", call.Name, err)
		}
	}
}

// Chats without a folder of their own work in the folder that opened first. No click may
// send their next command to another project.
func TestTheMainFolderStaysWhenAnAttachedFolderIsSaved(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	parent := realDir(t)
	first, second := filepath.Join(parent, "b"), filepath.Join(parent, "a")
	for _, folder := range []string{first, second, parent} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Attach(t.Context(), profile, folder, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	worksIn(t, dir, first)
	res := save(t, s, map[string]any{"roots": []string{first}})
	worksIn(t, dir, first)
	if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
		t.Fatal(err)
	}
	worksIn(t, dir, first)
	if err := s.RestartHub(t.Context(), profile, nil); err != nil {
		t.Fatal(err)
	}
	worksIn(t, dir, first)
}

// Folders that are gone stop the start of the Hub. Each can leave the list on its own, and
// then the others open again.
func TestFoldersThatAreGoneLeaveTheList(t *testing.T) {
	t.Parallel()
	s, _ := newService(t, nil)
	folder, parent := realDir(t), realDir(t)
	first, second := filepath.Join(parent, "first"), filepath.Join(parent, "second")
	for _, dir := range []string{first, second} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	save(t, s, map[string]any{"roots": []string{first, folder, second}, "activeRoot": first})
	if err := errors.Join(os.Remove(first), os.Remove(second)); err != nil {
		t.Fatal(err)
	}
	refused := func(name string) {
		t.Helper()
		if e := wantCode(t, s.StartHub(t.Context(), profile), api.CodeFolderMissing); !strings.Contains(e.Message, name) {
			t.Fatalf("the reason does not name %q: %s", name, e.Message)
		}
	}
	refused("first")
	save(t, s, map[string]any{"roots": []string{folder, second}, "activeRoot": ""})
	refused("second")
	save(t, s, map[string]any{"roots": []string{folder}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if folders := state(t, s).Folders; len(folders) != 1 || folders[0].MountID == "" {
		t.Fatalf("folders = %+v", folders)
	}
}
