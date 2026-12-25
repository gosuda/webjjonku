package update_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/release"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/update/updatetest"
)

const next = "v0.9.0"

// installed returns a page of releases, and the updater of a program on this computer.
func installed(t *testing.T) (*updatetest.Page, update.Updater) {
	t.Helper()
	page := updatetest.New(t, next)
	return page, update.Updater{Page: page.Page, Program: update.CLI, Version: "0.8.2", Path: updatetest.Installed(t, "0.8.2")}
}

func TestVersions(t *testing.T) {
	for _, c := range []struct {
		latest, version string
		newer           bool
	}{
		{"v0.8.3", "0.8.2", true},
		{"v0.8.3", "v0.8.2", true},
		{"v0.10.0", "0.9.9", true},
		{"v0.8.2", "0.8.2", false},
		{"v0.8.2", "0.8.2+dirty", false},
		{"v0.8.2", "0.9.0", false}, // never an older one
		{"v0.8.2", "0.8.3-0.20260102030405-abcdefabcdef+dirty", false},
		{"v0.8.3", "0.8.3-0.20260102030405-abcdefabcdef+dirty", true},
		{"v0.8.3", "0.8.3-rc.1", true},
		{"v0.8.3-rc.1", "0.8.2", false}, // not an official version
		{"v0.8.3", "dev", false},
		{"v0.8.3", "", false},
		{"v0.8.3", "0.0.0-20260102030405-abcdefabcdef", false},
	} {
		if got := update.Newer(c.latest, c.version); got != c.newer {
			t.Errorf("Newer(%q, %q) = %v", c.latest, c.version, got)
		}
	}
	for version, want := range map[string]bool{"0.8.2": true, "v1.0.0-0.2026-a": true, "dev": false, "": false, "0.0.0-2026-a": false} {
		if update.Known(version) != want {
			t.Errorf("Known(%q) = %v", version, !want)
		}
	}
	for _, c := range []struct {
		version, than string
		older         bool
	}{
		{"0.8.2", "0.9.0", true},
		{"0.9.0", "0.8.2", false},
		{"0.9.0", "v0.9.0", false},
		{"0.9.0-0.2026-a", "0.9.0", true},
		{"0.9.0-0.2026-a", "0.9.0-0.2027-b", false}, // two builds between versions
		{"dev", "0.9.0", false},
		{"0.8.2", "dev", false},
	} {
		if got := update.Older(c.version, c.than); got != c.older {
			t.Errorf("Older(%q, %q) = %v", c.version, c.than, got)
		}
	}
}

func TestCheckFindsANewerVersionWithAFile(t *testing.T) {
	page := updatetest.New(t, next)
	page.Publish(t, update.CLI, next, nil)
	u := update.Updater{Page: page.Page, Program: update.CLI, Version: "0.8.2"}
	check := func(want update.Found) {
		t.Helper()
		if found, err := u.Check(t.Context()); err != nil || found != want {
			t.Errorf("found = %+v, err = %v", found, err)
		}
	}
	check(update.Found{Latest: next, Newer: true, File: true})
	page.Asked()

	// A program that has the newest version asks only for its number.
	u.Version = "0.9.0"
	check(update.Found{Latest: next})
	if asked := page.Asked(); len(asked) != 1 {
		t.Errorf("asked for %v", asked)
	}
	// The release has no control panel.
	u.Version, u.Program = "0.8.2", update.Panel
	check(update.Found{Latest: next, Newer: true})

	page.SetLatest("v0.9.1") // without files
	if _, err := u.Check(t.Context()); err == nil {
		t.Error("a check without the list of files has no error")
	}
	page.SetLatest("")
	if _, err := u.Check(t.Context()); err == nil {
		t.Error("a check without an answer has no error")
	}
}

func TestInstallReplacesTheProgram(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	stopped := filepath.Join(filepath.Dir(u.Path), "."+filepath.Base(u.Path)+".1.new") // an update before this one
	if err := os.WriteFile(stopped, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := u.Install(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	if file != u.Path || updatetest.Says(t, file) != "0.9.0" {
		t.Errorf("%s says %s", file, updatetest.Says(t, file))
	}
	if left := updatetest.Beside(t, file); len(left) > 0 {
		t.Errorf("the update leaves %v", left)
	}
}

func TestInstallReplacesTheProgramBehindALink(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	file := u.Path
	u.Path = filepath.Join(t.TempDir(), "link"+filepath.Ext(file))
	if err := os.Symlink(file, u.Path); err != nil {
		t.Skip("this computer does not let me make links:", err)
	}
	if got, err := u.Install(t.Context(), next); err != nil || got != file {
		t.Fatalf("got %s, %v", got, err)
	}
	if info, err := os.Lstat(u.Path); err != nil || info.Mode()&os.ModeSymlink == 0 || updatetest.Says(t, u.Path) != "0.9.0" {
		t.Errorf("the link is %v, %v", info, err)
	}
}

// The usual case: terminals and Hubs still use the old program.
func TestInstallReplacesAProgramThatRuns(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	old := exec.Command(u.Path, "wait")
	in, err := old.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := old.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { _ = in.Close(); _ = old.Wait() })
	defer stop()
	if _, err := io.ReadFull(out, make([]byte, len("ready"))); err != nil {
		t.Fatal(err)
	}

	if _, err := u.Install(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if got := updatetest.Says(t, u.Path); got != "0.9.0" {
		t.Errorf("the program says %s", got)
	}
	stop()
	if err := os.WriteFile(u.Path+".mine.old", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	u.Clean()
	if left := updatetest.Beside(t, u.Path); len(left) != 1 {
		t.Errorf("after the end of the old program there are %v", left)
	}
}

func TestInstallKeepsTheProgramAfterAProblem(t *testing.T) {
	for name, c := range map[string]struct {
		publish func(t *testing.T, page *updatetest.Page)
		want    string
	}{
		"another file": {func(t *testing.T, page *updatetest.Page) {
			page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
			page.Put(next, updatetest.Archive(update.CLI, next),
				updatetest.Pack(t, updatetest.Entry(update.CLI, next), updatetest.Program(t, "0.8.1")))
		}, "checksum"},
		"no file for this system": {func(t *testing.T, page *updatetest.Page) {
			page.Put(next, "SHA256SUMS", []byte("00  webjjonku-v0.9.0-plan9-mips.tar.gz\n"))
		}, update.ErrNoFile.Error()},
		"no program in the archive": {func(t *testing.T, page *updatetest.Page) {
			page.PublishAs(t, update.CLI, next, "README.md", []byte("hello"))
		}, updatetest.Entry(update.CLI, next)},
		"another version": {func(t *testing.T, page *updatetest.Page) {
			page.Publish(t, update.CLI, next, updatetest.Program(t, "0.8.1"))
		}, "is not v0.9.0"},
		"a program that does not start": {func(t *testing.T, page *updatetest.Page) {
			page.Publish(t, update.CLI, next, []byte("#!/does/not/exist\n"))
		}, "does not start"},
	} {
		t.Run(name, func(t *testing.T) {
			page, u := installed(t)
			c.publish(t, page)
			if _, err := u.Install(t.Context(), next); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if got := updatetest.Says(t, u.Path); got != "0.8.2" {
				t.Errorf("the program says %s", got)
			}
			if left := updatetest.Beside(t, u.Path); len(left) > 0 {
				t.Errorf("the problem leaves %v", left)
			}
		})
	}
}

func TestInstallNeedsTheRightToChangeTheFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nothing refuses root")
	}
	for _, left := range []string{"", "lock", "1.new"} { // by an update with more rights that was stopped
		page, u := installed(t)
		dir := filepath.Dir(u.Path)
		if left != "" {
			if err := os.WriteFile(filepath.Join(dir, "."+filepath.Base(u.Path)+"."+left), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		readOnly(t, dir)
		if _, err := u.Install(t.Context(), next); !errors.Is(err, update.ErrFolder) || !strings.Contains(err.Error(), dir) {
			t.Errorf("left %q: err = %v", left, err)
		}
		if asked := page.Asked(); len(asked) > 0 {
			t.Errorf("it asked for %v before it knew that it cannot install", asked)
		}
	}
}

// A lock file of root that this user cannot open does not mean that another update runs.
func TestInstallNeedsTheRightToOpenTheLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nothing refuses root")
	}
	_, u := installed(t)
	lock := filepath.Join(filepath.Dir(u.Path), "."+filepath.Base(u.Path)+".lock")
	if err := os.WriteFile(lock, nil, 0); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("icacls", lock, "/deny", "*S-1-1-0:(R)").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if _, err := u.Install(t.Context(), next); !errors.Is(err, update.ErrFolder) || !strings.Contains(err.Error(), lock) {
		t.Errorf("err = %v", err)
	}
}

// readOnly takes the right to change a folder away until the end of the test.
func readOnly(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		return
	}
	const everyone = "*S-1-1-0"
	t.Cleanup(func() { _ = exec.Command("icacls", dir, "/remove:d", everyone).Run() })
	if out, err := exec.Command("icacls", dir, "/deny", everyone+":(WD,AD,DC)").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestInstallStops(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	defer page.Hold()()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		_, err := u.Install(ctx, next)
		done <- err
	}()
	for len(page.Asked()) == 0 {
		runtime.Gosched()
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if left := updatetest.Beside(t, u.Path); len(left) > 0 || updatetest.Says(t, u.Path) != "0.8.2" {
		t.Errorf("it leaves %v", left)
	}
}

// Two terminals, or a terminal and the control panel, can want the same update.
func TestOnlyOneUpdateRunsAtATime(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	release := page.Hold()
	defer release()
	first := make(chan error)
	go func() {
		_, err := u.Install(t.Context(), next)
		first <- err
	}()
	for len(page.Asked()) == 0 {
		runtime.Gosched()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := u.Install(ctx, next); !errors.Is(err, update.ErrBusy) {
		t.Errorf("the second update says %v", err)
	}
	u.Clean() // another start of the program does not disturb it
	release()
	if err := <-first; err != nil {
		t.Errorf("the first update says %v", err)
	}
	if left := updatetest.Beside(t, u.Path); len(left) > 0 || updatetest.Says(t, u.Path) != "0.9.0" {
		t.Errorf("the updates leave %v and the version %s", left, updatetest.Says(t, u.Path))
	}
}

// A computer can stop at any moment.
func TestTheNextStartRemovesWhatAStoppedUpdateLeft(t *testing.T) {
	page, u := installed(t)
	page.Publish(t, update.CLI, next, updatetest.Program(t, "0.9.0"))
	defer page.Hold()()
	stopped := exec.Command(os.Args[0], "-test.run", "^TestHelperInstall$")
	temp := t.TempDir()
	stopped.Env = append(os.Environ(), "HELPER_INSTALL="+u.Path, "HELPER_PAGE="+page.URL, "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp)
	if err := stopped.Start(); err != nil {
		t.Fatal(err)
	}
	for !slices.ContainsFunc(page.Asked(), func(r string) bool { return strings.HasSuffix(r, updatetest.Archive(update.CLI, next)) }) {
		time.Sleep(10 * time.Millisecond)
	}
	_ = stopped.Process.Kill()
	_ = stopped.Wait()
	if len(updatetest.Beside(t, u.Path)) == 0 {
		t.Fatal("the stopped update left nothing, so this test shows nothing")
	}
	if elsewhere, err := os.ReadDir(temp); err != nil || len(elsewhere) > 0 {
		t.Errorf("nobody removes %v, %v", elsewhere, err)
	}
	panel := filepath.Join(filepath.Dir(u.Path), ".webjjonku-gui.1.new") // of another program
	if err := os.WriteFile(panel, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	u.Clean()
	if left := updatetest.Beside(t, u.Path); len(left) != 1 {
		t.Errorf("after the next start there are %v", left)
	}
}

// TestHelperInstall is the process that TestTheNextStartRemovesWhatAStoppedUpdateLeft stops.
func TestHelperInstall(t *testing.T) {
	file := os.Getenv("HELPER_INSTALL")
	if file == "" {
		t.Skip("a part of another test")
	}
	u := update.Updater{Page: release.Page{URL: os.Getenv("HELPER_PAGE"), Client: http.DefaultClient}, Program: update.CLI, Version: "0.8.2", Path: file}
	_, err := u.Install(t.Context(), next)
	t.Error("the update ended:", err)
}
