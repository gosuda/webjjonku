package platform_test

import (
	"bufio"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/platform"
)

func TestDefaultConfigDirAndProfiles(t *testing.T) {
	// Not parallel because t.Setenv mutates process environment.
	customBase := filepath.Join(t.TempDir(), "custom-base")
	t.Setenv(platform.EnvConfigDir, customBase)

	got, err := platform.DefaultConfigDir("")
	if err != nil {
		t.Fatalf("DefaultConfigDir empty profile: %v", err)
	}
	if got != customBase {
		t.Fatalf("expected %q, got %q", customBase, got)
	}

	gotWork, err := platform.DefaultConfigDir("work")
	if err != nil {
		t.Fatalf("DefaultConfigDir work: %v", err)
	}
	wantWork := filepath.Join(customBase, "profiles", "work")
	if gotWork != wantWork {
		t.Fatalf("expected %q, got %q", wantWork, gotWork)
	}

	if _, err := platform.DefaultConfigDir("../escape"); err == nil {
		t.Fatalf("expected traversal profile to be rejected")
	}

	if runtime.GOOS != "windows" {
		t.Setenv(platform.EnvConfigDir, "")
		xdg := filepath.Join(t.TempDir(), "xdg")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		gotXDG, err := platform.DefaultConfigDir("")
		if err != nil {
			t.Fatalf("DefaultConfigDir XDG: %v", err)
		}
		wantXDG := filepath.Join(xdg, "webjjonku")
		if gotXDG != wantXDG {
			t.Fatalf("expected %q, got %q", wantXDG, gotXDG)
		}
	}
}

func TestNullDevice(t *testing.T) {
	t.Parallel()
	got := platform.NullDevice()
	if runtime.GOOS == "windows" {
		if got != "NUL" {
			t.Fatalf("expected NUL on windows, got %q", got)
		}
	} else {
		if got != "/dev/null" {
			t.Fatalf("expected /dev/null on unix, got %q", got)
		}
	}
}

func TestUnixProcessGroupInterruptAndKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix PGID test")
	}
	t.Parallel()

	startSyncedGroup := func(t *testing.T, script string) (*exec.Cmd, *platform.ProcessGroup, func()) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", script)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		pg, err := platform.StartProcessGroup(cmd)
		if err != nil {
			_ = stdin.Close()
			t.Fatalf("StartProcessGroup: %v", err)
		}

		readyCh := make(chan error, 1)
		go func() {
			line, readErr := bufio.NewReader(stdout).ReadString('\n')
			if readErr != nil {
				readyCh <- readErr
				return
			}
			if strings.TrimSpace(line) != "ready" {
				readyCh <- fmt.Errorf("unexpected ready line %q", line)
				return
			}
			readyCh <- nil
		}()

		select {
		case err := <-readyCh:
			if err != nil {
				_ = pg.Kill()
				_ = stdin.Close()
				_ = cmd.Wait()
				_ = pg.Close()
				t.Fatalf("wait for process group ready: %v", err)
			}
		case <-time.After(3 * time.Second):
			_ = pg.Kill()
			_ = stdin.Close()
			<-readyCh
			_ = cmd.Wait()
			_ = pg.Close()
			t.Fatalf("process group did not signal ready")
		}

		cleanup := func() {
			_ = stdin.Close()
			_ = pg.Close()
		}
		return cmd, pg, cleanup
	}

	t.Run("interrupt stops child group", func(t *testing.T) {
		t.Parallel()
		script := `trap "exit 130" INT; /bin/sh -c 'trap "exit 130" INT; echo ready; read unused'`
		cmd, pg, cleanup := startSyncedGroup(t, script)
		defer cleanup()

		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()

		if err := pg.Interrupt(); err != nil {
			_ = pg.Kill()
			<-waitCh
			t.Fatalf("Interrupt: %v", err)
		}
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
			_ = pg.Kill()
			<-waitCh
			t.Fatalf("process group did not exit after Interrupt")
		}
	})

	t.Run("kill terminates SIGINT-trapping group", func(t *testing.T) {
		t.Parallel()
		script := `trap "" INT; /bin/sh -c 'trap "" INT; echo ready; read unused'`
		cmd, pg, cleanup := startSyncedGroup(t, script)
		defer cleanup()

		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()

		if err := pg.Kill(); err != nil {
			<-waitCh
			t.Fatalf("Kill: %v", err)
		}
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("process group did not exit after Kill")
		}
	})
}
