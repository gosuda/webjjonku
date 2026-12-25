package sharedfile_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/sharedfile"
)

func TestReplaceWhileAnotherReads(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, readErr := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				readErr <- nil
				return
			default:
				if data, err := sharedfile.Read(target); err != nil || string(data) != "content" {
					readErr <- err
					return
				}
			}
		}
	}()
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		tmp := filepath.Join(dir, "tmp")
		if err := os.WriteFile(tmp, []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := sharedfile.Replace(tmp, target); err != nil {
			t.Fatalf("replace: %v", err)
		}
	}
	close(stop)
	if err := <-readErr; err != nil {
		t.Fatalf("read: %v", err)
	}
}

func TestAMissingFileIsReportedAtOnce(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	begin := time.Now()
	if _, err := sharedfile.Read(missing); !os.IsNotExist(err) {
		t.Fatalf("read = %v", err)
	}
	if err := sharedfile.Replace(missing, missing+"2"); !os.IsNotExist(err) {
		t.Fatalf("replace = %v", err)
	}
	if took := time.Since(begin); took > 200*time.Millisecond {
		t.Fatalf("waited %s for a file that does not exist", took)
	}
}
