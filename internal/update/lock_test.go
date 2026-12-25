package update

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Updates can end and start at the same moment, again and again.
func TestAloneIsAlone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "webjjonku")
	var inside, twice, held, wrong atomic.Int64
	var others sync.WaitGroup
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); others.Wait() {
		for range 4 {
			others.Go(func() {
				for range 200 {
					done, err := alone(file)
					if errors.Is(err, ErrBusy) {
						continue
					}
					if err != nil {
						if wrong.Add(1) == 1 {
							t.Error(err)
						}
						continue
					}
					held.Add(1)
					if inside.Add(1) > 1 {
						twice.Add(1)
					}
					time.Sleep(100 * time.Microsecond)
					inside.Add(-1)
					done()
				}
			})
		}
	}
	if twice.Load() > 0 || wrong.Load() > 0 || held.Load() < 100 {
		t.Errorf("two at once %d times, %d other errors, held %d times", twice.Load(), wrong.Load(), held.Load())
	}
	done, err := alone(file)
	if err != nil {
		t.Fatal(err)
	}
	done()
	if left, _ := os.ReadDir(filepath.Dir(file)); len(left) > 0 {
		t.Errorf("it leaves %v", left)
	}
}
