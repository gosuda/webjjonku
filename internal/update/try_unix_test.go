//go:build !windows

package update

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/update/updatetest"
)

// A process that this one starts at the same moment has every open file until it really runs.
// The control panel starts Git often, and nobody can start a program that is open for writing.
func TestAProgramThatIsStillOpenStartsAMomentLater(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fresh")
	if err := os.WriteFile(file, updatetest.Program(t, "0.9.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	open, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(200*time.Millisecond, func() { _ = open.Close() })
	if err := try(t.Context(), file, "v0.9.0"); err != nil {
		t.Error(err)
	}
}

// A stopped update of root can leave its lock file, and then each user must be able to open it.
func TestEveryUserCanOpenTheLock(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	file := filepath.Join(t.TempDir(), "webjjonku")
	done, err := alone(file)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	info, err := os.Stat(filepath.Join(filepath.Dir(file), ".webjjonku.lock"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("%v, %v", info, err)
	}
}
