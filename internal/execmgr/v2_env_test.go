package execmgr

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExecRequestPerDirectoryEnvAndPWD(t *testing.T) {
	t.Parallel()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	mgr := New(WithDefaultWorkdir(dir))
	defer func() { _ = mgr.Close() }()

	cmd := "printf '%s|%s|%s' \"$MOUNT_CRED_TEST\" \"$WEBJJONKU_KEY\" \"$PWD\""
	if runtime.GOOS == "windows" {
		cmd = "echo %MOUNT_CRED_TEST%|%WEBJJONKU_KEY%|%CD%"
	}

	env := append([]string{}, os.Environ()...)
	env = append(env,
		"MOUNT_CRED_TEST=isolated-work-profile",
		"WEBJJONKU_KEY=must-be-scrubbed",
		"PWD=/wrong/dir",
	)

	res, err := mgr.ExecCommand(context.Background(), ExecRequest{
		Cmd:         cmd,
		Workdir:     dir,
		Env:         env,
		YieldTimeMS: 5000,
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if !strings.Contains(res.Output, "isolated-work-profile") {
		t.Fatalf("expected isolated env var in output, got: %q", res.Output)
	}
	if strings.Contains(res.Output, "must-be-scrubbed") {
		t.Fatalf("WEBJJONKU_KEY leaked into command output: %q", res.Output)
	}
	if runtime.GOOS != "windows" && !strings.Contains(res.Output, dir) {
		t.Fatalf("expected PWD=%q in output, got: %q", dir, res.Output)
	}
}
