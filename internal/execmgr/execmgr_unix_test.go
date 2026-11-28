//go:build unix

package execmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCtrlCKillsBackgroundGrandchildInProcessGroup(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	mgr := New(WithDefaultWorkdir(tmp))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	pidFile := filepath.Join(tmp, "grandchild.pid")
	startRes, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         fmt.Sprintf(`sh -c 'sleep 30 & echo $! > %q; wait'`, pidFile),
		Shell:       "sh",
		YieldTimeMS: 300,
	})
	if err != nil {
		t.Fatalf("ExecCommand failed: %v", err)
	}
	if startRes.Exited || startRes.SessionID <= 0 {
		t.Fatalf("expected live session_id, got %+v", startRes)
	}

	var grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(pidFile)
		if readErr == nil && strings.TrimSpace(string(raw)) != "" {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr == nil && pid > 1 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if grandchildPID <= 1 {
		t.Fatalf("grandchild.pid was not written within timeout")
	}

	intRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   startRes.SessionID,
		Chars:       "\u0003",
		YieldTimeMS: 3000,
	})
	if err != nil {
		t.Fatalf("WriteStdin Ctrl-C failed: %v", err)
	}
	if !intRes.Exited {
		t.Fatalf("expected session to exit after Ctrl-C, got %+v", intRes)
	}

	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if errors.Is(syscall.Kill(grandchildPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("background grandchild pid %d survived Ctrl-C process-group interrupt", grandchildPID)
}
