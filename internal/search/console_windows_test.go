package search

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

// This test binary plays two more parts: a program without a console, as the Hub is, and an
// rg.exe that notes whether it has a console window.
func init() {
	exe, _ := os.Executable()
	switch {
	case strings.EqualFold(filepath.Base(exe), "rg.exe"):
		window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
		if err := os.WriteFile(os.Getenv("WINDOW_LIST"), fmt.Appendf(nil, "window %t", window != 0), 0o600); err != nil {
			os.Exit(90)
		}
		os.Exit(1) // no match
	case os.Getenv("SEARCH_IN") != "":
		if err := searchWithoutConsole(os.Getenv("SEARCH_IN")); err != nil {
			fmt.Print(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func searchWithoutConsole(dir string) error {
	ws, err := workspace.NewManager([]string{dir}, dir)
	if err != nil {
		return err
	}
	defer func() { _ = ws.Close() }()
	eng := NewEngine(ws, hashline.NewEditStore(), artifact.NewStore(dir), loopguard.NewGuard())
	_, err = eng.Grep(context.Background(), GrepRequest{Pattern: "needle"})
	return err
}

func TestSearchOpensNoConsoleWindow(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	bin, folder := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rg.exe"), program, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("hay\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(t.TempDir(), "windows.txt")
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "PATH="+bin, "SEARCH_IN="+folder, "WINDOW_LIST="+list)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	seen, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	if string(seen) != "window false" {
		t.Fatalf("rg: %s", seen)
	}
}
