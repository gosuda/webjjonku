package failure_test

import (
	"fmt"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/failure"
)

// Windows refuses to rename or remove a file that another program reads, and a control
// panel reads the log again and again.
func TestTheLogRotatesWhileAnotherReads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := failure.NewStore(dir, failure.WithMaxFileBytes(2<<10))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	store.Record(failure.Input{Class: failure.ClassRelay, Error: "first"})

	stop, failed := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(failed)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := failure.LoadRecords(dir, 5, ""); err != nil {
				failed <- fmt.Errorf("read: %w", err)
				return
			}
		}
	}()
	lost := 0
	for i := range 200 {
		text := fmt.Sprintf("problem %d %s", i, strings.Repeat("x", 300))
		store.Record(failure.Input{Class: failure.ClassRelay, Error: text})
		if err := store.LastError(); err != nil {
			if lost++; lost == 1 {
				t.Log(err)
			}
		}
	}
	close(stop)
	if err := <-failed; err != nil {
		t.Error(err)
	}
	if lost > 0 {
		t.Errorf("%d of 200 records are lost", lost)
	}
}
