package execmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/security"
)

// TestShellAllowlistAndArgs verifies the basename allowlist, path-stripping security
// invariant, path-traversal rejection, and shell argument construction across POSIX,
// PowerShell, and Cmd shells.
func TestShellAllowlistAndArgs(t *testing.T) {
	t.Parallel()

	t.Run("allowed basenames normalize and strip exe suffix", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			input string
			want  string
		}{
			{"sh", "sh"},
			{"bash", "bash"},
			{"zsh", "zsh"},
			{"pwsh", "pwsh"},
			{"powershell", "powershell"},
			{"cmd", "cmd"},
			{"BASH", "bash"},
			{"PwSh.EXE", "pwsh"},
			{"cmd.exe", "cmd"},
			{"/bin/sh", "sh"},
			{"/usr/local/bin/zsh", "zsh"},
			{`C:\Windows\System32\cmd.exe`, "cmd"},
			{`C:\Program Files\PowerShell\7\pwsh.exe`, "pwsh"},
		}
		for _, tc := range cases {
			got, err := NormalizeShellName(tc.input)
			if err != nil {
				t.Fatalf("NormalizeShellName(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeShellName(%q) = %q, want %q", tc.input, got, tc.want)
			}
		}
	})

	t.Run("disallowed shells and path traversal are rejected", func(t *testing.T) {
		t.Parallel()
		bad := []string{
			"python",
			"python3",
			"/usr/bin/env",
			"/tmp/evil/custom-shell",
			"fish",
			"../bin/sh",
			`/bin/../bin/bash`,
			`C:\Windows\..\System32\cmd.exe`,
			"/bin/sh/",
			"sh\x00evil",
			"bash\necho hi",
			"sh.sh",
			"cmd.bat",
		}
		for _, in := range bad {
			got, err := NormalizeShellName(in)
			if err == nil {
				t.Fatalf("NormalizeShellName(%q) succeeded with %q, want error", in, got)
			}
			if !errors.Is(err, ErrUnsupportedShell) {
				t.Fatalf("NormalizeShellName(%q) error = %v, want ErrUnsupportedShell", in, err)
			}
		}
	})

	t.Run("resolve never executes arbitrary model-supplied directory path", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("unix fake executable test")
		}
		tmp := t.TempDir()
		fakeSh := filepath.Join(tmp, "sh")
		if err := os.WriteFile(fakeSh, []byte("#!/bin/sh\necho PWNED\n"), 0o755); err != nil {
			t.Fatalf("write fake sh: %v", err)
		}
		spec, err := ResolveShell(fakeSh)
		if err != nil {
			t.Fatalf("ResolveShell(%q) error: %v", fakeSh, err)
		}
		if spec.Name != "sh" {
			t.Fatalf("spec.Name = %q, want sh", spec.Name)
		}
		if spec.Binary == fakeSh {
			t.Fatalf("ResolveShell executed model-supplied path %q directly", spec.Binary)
		}
	})

	t.Run("invocation args for posix cmd and powershell preserve exit code", func(t *testing.T) {
		t.Parallel()
		checkPosixArgs(t)
		checkCmdArgs(t)
		checkPowerShellArgs(t)
	})
}

func checkPosixArgs(t *testing.T) {
	t.Helper()
	posixArgs, err := BuildShellArgs("bash", "echo hello")
	if err != nil {
		t.Fatalf("BuildShellArgs(bash): %v", err)
	}
	if len(posixArgs) != 2 || posixArgs[0] != "-c" || posixArgs[1] != "echo hello" {
		t.Fatalf("posixArgs = %#v, want [-c \"echo hello\"]", posixArgs)
	}
}

func checkCmdArgs(t *testing.T) {
	t.Helper()
	cmdArgs, err := BuildShellArgs("cmd", "echo hello")
	if err != nil {
		t.Fatalf("BuildShellArgs(cmd): %v", err)
	}
	if len(cmdArgs) != 2 || cmdArgs[0] != "/c" || cmdArgs[1] != "echo hello" {
		t.Fatalf("cmdArgs = %#v, want [/c \"echo hello\"]", cmdArgs)
	}
}

func checkPowerShellArgs(t *testing.T) {
	t.Helper()
	for _, ps := range []string{"pwsh", "powershell"} {
		psArgs, err := BuildShellArgs(ps, "Write-Output hi # comment")
		if err != nil {
			t.Fatalf("BuildShellArgs(%s): %v", ps, err)
		}
		if len(psArgs) != 3 || psArgs[0] != "-NoProfile" || psArgs[1] != "-Command" {
			t.Fatalf("psArgs = %#v, want [-NoProfile -Command <wrapped>]", psArgs)
		}
		wrapped := psArgs[2]
		if !strings.Contains(wrapped, "$LASTEXITCODE") || !strings.Contains(wrapped, "$?") {
			t.Fatalf("PowerShell wrapper %q must preserve $LASTEXITCODE and $?", wrapped)
		}
		// Trailing comment in command must not comment out closing brace.
		if !strings.Contains(wrapped, "Write-Output hi # comment\n}") {
			t.Fatalf("PowerShell wrapper %q must separate command from closing brace with newline", wrapped)
		}
	}
}

// TestClampYieldMS verifies strict [250, 30000]ms yield clamping and default fallback.
func TestClampYieldMS(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		requested int
		def       int
		wantMS    int
	}{
		{"zero uses exec default", 0, DefaultExecYieldMS, 30000},
		{"negative uses poll default", -500, DefaultPollYieldMS, 5000},
		{"zero uses write default", 0, DefaultWriteYieldMS, 250},
		{"below min clamps to 250", 1, DefaultExecYieldMS, 250},
		{"below min 249 clamps to 250", 249, DefaultExecYieldMS, 250},
		{"exact min preserved", 250, DefaultExecYieldMS, 250},
		{"mid value preserved", 1234, DefaultExecYieldMS, 1234},
		{"exact max preserved", 30000, DefaultExecYieldMS, 30000},
		{"above max clamps to 30000", 30001, DefaultExecYieldMS, 30000},
		{"huge value clamps to 30000", 999999, DefaultExecYieldMS, 30000},
		{"small default also clamped to min", 0, 10, 250},
		{"huge default also clamped to max", 0, 60000, 30000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClampYieldMS(tc.requested, tc.def)
			want := time.Duration(tc.wantMS) * time.Millisecond
			if got != want {
				t.Fatalf("ClampYieldMS(%d, %d) = %v, want %v", tc.requested, tc.def, got, want)
			}
		})
	}
}

// TestPendingBufferHeadTailAndUTF8Boundary attacks the 1 MiB (512 KiB head + 512 KiB tail)
// ring buffer with overflow writes and multi-byte UTF-8 runes straddling the exact 512 KiB
// boundary.
func TestPendingBufferHeadTailAndUTF8Boundary(t *testing.T) {
	t.Parallel()

	t.Run("exact 1 MiB capacity with overflow elides middle and preserves head and tail", func(t *testing.T) {
		t.Parallel()
		buf := NewDefaultPendingBuffer()

		// Build a 1.5 MiB payload with distinct head, middle, and tail markers.
		headPrefix := "HEAD_START_MARKER\n"
		tailSuffix := "\nTAIL_END_MARKER"

		// Fill 512 KiB head, 512 KiB middle (to be elided), and 512 KiB tail.
		var payload bytes.Buffer
		payload.WriteString(headPrefix)
		payload.Write(bytes.Repeat([]byte("A"), PendingHeadBytes-len(headPrefix)))
		payload.Write(bytes.Repeat([]byte("M"), 512*1024))
		payload.Write(bytes.Repeat([]byte("Z"), PendingTailBytes-len(tailSuffix)))
		payload.WriteString(tailSuffix)

		n, err := buf.Write(payload.Bytes())
		if err != nil || n != payload.Len() {
			t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, payload.Len())
		}
		buf.CloseEOF()

		out, elided := buf.Drain()
		if elided != 512*1024 {
			t.Fatalf("elided = %d, want %d", elided, 512*1024)
		}
		if !strings.HasPrefix(out, headPrefix) {
			t.Fatalf("drained output missing head prefix")
		}
		if !strings.HasSuffix(out, tailSuffix) {
			t.Fatalf("drained output missing tail suffix")
		}
		if !strings.Contains(out, "elided") {
			t.Fatalf("drained output missing elision notice")
		}
		if !utf8.ValidString(out) {
			t.Fatalf("drained output is not valid UTF-8")
		}
		if buf.HasData() {
			t.Fatalf("buffer still reports HasData after Drain")
		}
	})

	t.Run("multi-byte UTF-8 Korean and emoji split across 512 KiB boundary stay valid UTF-8", func(t *testing.T) {
		t.Parallel()
		// Test all offsets around the 512 KiB head boundary and tail boundary so both
		// 3-byte Korean ("가") and 4-byte emoji ("😀") are split mid-rune.
		for _, pad := range []int{0, 1, 2, 3} {
			buf := NewDefaultPendingBuffer()

			// Head ends mid-rune right at PendingHeadBytes.
			headFill := bytes.Repeat([]byte("x"), PendingHeadBytes-pad)
			if _, err := buf.Write(headFill); err != nil {
				t.Fatalf("write headFill: %v", err)
			}
			// Write repeating Korean (3B) and emoji (4B) exceeding tail capacity so elision occurs
			// and tail start also lands mid-rune.
			unit := []byte("가나다😀🚀")
			chunk := bytes.Repeat(unit, 1024) // ~17 KiB
			for written := 0; written < PendingTailBytes+200*1024; written += len(chunk) {
				if _, err := buf.Write(chunk); err != nil {
					t.Fatalf("write utf8 chunk: %v", err)
				}
			}
			buf.CloseEOF()

			out, elided := buf.Drain()
			if elided <= 0 {
				t.Fatalf("pad=%d: expected elided > 0, got %d", pad, elided)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("pad=%d: drained output contains invalid UTF-8 across boundary", pad)
			}
			if strings.ContainsRune(out, utf8.RuneError) {
				t.Fatalf("pad=%d: drained output contains replacement rune", pad)
			}
		}
	})

	t.Run("concurrent writers and drainers stay race-free and UTF-8 safe", func(t *testing.T) {
		t.Parallel()
		buf := NewPendingBuffer(4096, 4096)
		var wg sync.WaitGroup
		wg.Go(func() {
			msg := []byte("한글로그😀\n")
			for range 2000 {
				_, _ = buf.Write(msg)
			}
			buf.CloseEOF()
		})

		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()

		var totalDrained int
		for !buf.IsEOF() || buf.HasData() {
			out, _ := buf.Drain()
			if !utf8.ValidString(out) {
				t.Fatalf("mid-stream drain produced invalid UTF-8")
			}
			totalDrained += len(out)
			if !buf.IsEOF() && !buf.HasData() {
				waitPending(buf, timer)
			}
		}
		wg.Wait()
		if totalDrained == 0 {
			t.Fatalf("expected non-empty drained output")
		}
	})
}

func waitPending(buf *PendingBuffer, timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(50 * time.Millisecond)
	select {
	case <-buf.Notify():
	case <-buf.EOF():
	case <-timer.C:
	}
}

func TestExecCommandFastSuccessAndFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	checkFastSuccess(t, ctx, mgr)
	checkFastFailure(t, ctx, mgr)
}

func checkFastSuccess(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	// Exit 0 inside yield.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:   "printf 'hello-webjjonku\\n'",
		Shell: "sh",
	})
	if err != nil {
		t.Fatalf("ExecCommand success failed: %v", err)
	}
	if !res.Exited {
		t.Fatalf("expected Exited=true, got false (session=%d)", res.SessionID)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("ExitCode = %v, want 0", res.ExitCode)
	}
	if res.SessionID != 0 {
		t.Fatalf("expected SessionID=0 on exited command, got %d", res.SessionID)
	}
	if strings.TrimSpace(res.Output) != "hello-webjjonku" {
		t.Fatalf("Output = %q, want hello-webjjonku", res.Output)
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0", mgr.ActiveCount())
	}
}

func checkFastFailure(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	// Non-zero exit recorded in RecentFailedCommands.
	failRes, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:   "echo 'boom failure detail' >&2; exit 42",
		Shell: "sh",
	})
	if err != nil {
		t.Fatalf("ExecCommand non-zero returned transport err: %v", err)
	}
	if !failRes.Exited || failRes.ExitCode == nil || *failRes.ExitCode != 42 {
		t.Fatalf("expected Exited=true ExitCode=42, got Exited=%v ExitCode=%v", failRes.Exited, failRes.ExitCode)
	}
	if !strings.Contains(failRes.Output, "boom failure detail") {
		t.Fatalf("stderr output missing: %q", failRes.Output)
	}
	failed := mgr.RecentFailedCommands(10)
	if len(failed) != 1 || failed[0].ExitCode != 42 {
		t.Fatalf("RecentFailedCommands = %#v, want 1 entry with exit 42", failed)
	}
}

func TestExecCommandInteractiveSessionAndWriteStdin(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	res := startInteractiveSession(t, ctx, mgr)
	pollRes := pollInteractiveSession(t, ctx, mgr, res.SessionID)
	finishInteractiveSession(t, ctx, mgr, res, pollRes)

	// Missing session returns actionable error.
	var err error
	_, err = mgr.WriteStdin(ctx, WriteStdinRequest{SessionID: res.SessionID})
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("missing session error = %v, want ErrSessionNotFound", err)
	}
}

func startInteractiveSession(t *testing.T, ctx context.Context, mgr *Manager) ExecResult {
	t.Helper()
	// Start interactive command that waits for a line on stdin, prints it, then exits 0.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         `echo READY; read line; echo "GOT:$line"; exit 0`,
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil {
		t.Fatalf("ExecCommand interactive failed: %v", err)
	}
	if res.Exited {
		t.Fatalf("expected Exited=false for interactive command, got Exited=true output=%q", res.Output)
	}
	if res.SessionID < 1 {
		t.Fatalf("expected SessionID >= 1, got %d", res.SessionID)
	}
	if mgr.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1", mgr.ActiveCount())
	}
	return res
}

func pollInteractiveSession(t *testing.T, ctx context.Context, mgr *Manager, sessionID int) ExecResult {
	t.Helper()
	// Poll with empty chars while still waiting for stdin.
	pollRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   sessionID,
		Chars:       "",
		YieldTimeMS: 250,
	})
	if err != nil {
		t.Fatalf("WriteStdin poll failed: %v", err)
	}
	if pollRes.Exited {
		t.Fatalf("expected still running on poll, got Exited=true")
	}
	return pollRes
}

func finishInteractiveSession(t *testing.T, ctx context.Context, mgr *Manager, res, pollRes ExecResult) {
	t.Helper()
	// Send input line to complete the command.
	doneRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   res.SessionID,
		Chars:       "secret-ping\n",
		YieldTimeMS: 2000,
	})
	if err != nil {
		t.Fatalf("WriteStdin write failed: %v", err)
	}
	if !doneRes.Exited {
		t.Fatalf("expected Exited=true after sending line, output=%q", doneRes.Output)
	}
	if doneRes.ExitCode == nil || *doneRes.ExitCode != 0 {
		t.Fatalf("ExitCode = %v, want 0", doneRes.ExitCode)
	}
	combined := res.Output + pollRes.Output + doneRes.Output
	if !strings.Contains(combined, "READY") || !strings.Contains(combined, "GOT:secret-ping") {
		t.Fatalf("combined output = %q, want READY and GOT:secret-ping", combined)
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0 after exit", mgr.ActiveCount())
	}
}

func TestWriteStdinCtrlCEscalationAndForceKill(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix signal escalation test")
	}

	tmp := t.TempDir()
	// Use default 2s InterruptEscalationGrace to verify the real ~2s escalation contract.
	mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	// Process traps and ignores SIGINT, so lone "\u0003" MUST escalate to SIGKILL after ~2s.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         `trap '' INT; echo TRAPPED; while true; do sleep 1; done`,
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil {
		t.Fatalf("ExecCommand trap failed: %v", err)
	}
	if res.Exited || res.SessionID < 1 {
		t.Fatalf("expected live session, got Exited=%v SessionID=%d", res.Exited, res.SessionID)
	}

	start := time.Now()
	intRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID: res.SessionID,
		Chars:     "\u0003",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("WriteStdin Ctrl-C failed: %v", err)
	}
	if !intRes.Exited {
		t.Fatalf("expected SIGINT-ignoring process to be terminated via SIGKILL escalation")
	}
	if elapsed < 1800*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("escalation elapsed = %v, want ~2s (between 1.8s and 6s)", elapsed)
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d, want 0 after Ctrl-C escalation", mgr.ActiveCount())
	}

	// ForceKill terminates immediately without waiting 2s.
	res2, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         `trap '' INT; while true; do sleep 1; done`,
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil {
		t.Fatalf("ExecCommand force-kill setup failed: %v", err)
	}
	if res2.Exited {
		t.Fatalf("expected running session")
	}

	fkStart := time.Now()
	fkRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID: res2.SessionID,
		ForceKill: true,
	})
	fkElapsed := time.Since(fkStart)
	if err != nil {
		t.Fatalf("WriteStdin ForceKill failed: %v", err)
	}
	if !fkRes.Exited {
		t.Fatalf("expected ForceKill to terminate process immediately")
	}
	if fkElapsed > 1500*time.Millisecond {
		t.Fatalf("ForceKill took %v, expected immediate kill (<1.5s)", fkElapsed)
	}
}

func TestExecCommandSecurityGuardrailAndEnvScrubbing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	marker := filepath.Join(tmp, "should-not-exist")
	customEnv := func() []string {
		base := os.Environ()
		return append(base,
			"WEBJJONKU_PIN=999999",
			"WEBJJONKU_IPC_TOKEN=super-secret-ipc",
			"WEBJJONKU_OAUTH_SECRET=oauth-secret",
			"NORMAL_DEV_VAR=keep-me-123",
		)
	}
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithEnviron(customEnv),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	// Blocked catastrophic command must fail BEFORE spawning anything.
	_, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:   fmt.Sprintf("touch %s && rm -rf /", marker),
		Shell: "sh",
	})
	if err == nil {
		t.Fatalf("expected catastrophic command to be rejected")
	}
	if !errors.Is(err, security.ErrBlockedCommand) {
		t.Fatalf("error = %v, want security.ErrBlockedCommand", err)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("blocked command executed side effect before rejection")
	}

	// Env scrubbing strips internal vars while preserving normal dev vars.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:   `printf "PIN=%s|IPC=%s|OAUTH=%s|DEV=%s" "$WEBJJONKU_PIN" "$WEBJJONKU_IPC_TOKEN" "$WEBJJONKU_OAUTH_SECRET" "$NORMAL_DEV_VAR"`,
		Shell: "sh",
	})
	if err != nil {
		t.Fatalf("ExecCommand env test failed: %v", err)
	}
	want := "PIN=|IPC=|OAUTH=|DEV=keep-me-123"
	if res.Output != want {
		t.Fatalf("env output = %q, want %q", res.Output, want)
	}
}

func TestExecCommandArtifactSpillAndRawBypass(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	store := artifact.NewStore(tmp)
	mgr := New(WithArtifactStore(store), WithDefaultWorkdir(tmp))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	checkLargeSpill(t, ctx, mgr)
	writeGoTestFiles(t, tmp)
	checkMinimizedGoTest(t, ctx, mgr)
	checkRawGoTest(t, ctx, mgr)
	checkTokenBudget(t, ctx, mgr)
}

func checkLargeSpill(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	// 1. Large output (>16 KiB) must spill to artifact://N.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:   `i=0; while [ $i -lt 500 ]; do echo "line-$i-0123456789abcdefghijklmnopqrstuvwxyz0123456789"; i=$((i+1)); done`,
		Shell: "sh",
	})
	if err != nil {
		t.Fatalf("ExecCommand large output failed: %v", err)
	}
	if !res.Exited || !res.Spilled {
		t.Fatalf("expected Exited=true Spilled=true, got Exited=%v Spilled=%v", res.Exited, res.Spilled)
	}
	if !strings.HasPrefix(res.ArtifactURI, "artifact://") {
		t.Fatalf("ArtifactURI = %q, want artifact://N", res.ArtifactURI)
	}
	if !strings.Contains(res.Output, "[raw: "+res.ArtifactURI+"]") {
		t.Fatalf("Output missing raw artifact pointer %q: %q", res.ArtifactURI, res.Output)
	}
}

func writeGoTestFiles(t *testing.T, tmp string) {
	t.Helper()
	// 2. Minimizer applies on go test-like command when Raw=false, and spills BEFORE minimizing.
	// Emit a synthetic passing `go test` output via `go test` command name recognition.
	// Wait: use a small script or real `go test`? Better: verify with a tiny `go test` or
	// shell command that starts with a recognized command or test raw=true vs raw=false via
	// a real `git status` or `go test` in tmp!
	// Let's write a tiny valid Go test in tmp and run `go test -v ./...` with Raw=false vs Raw=true!
	goMod := "module example.com/exectest\n\ngo 1.21\n"
	goTest := `package exectest
import "testing"
func TestOne(t *testing.T) { t.Log("pass-one") }
func TestTwo(t *testing.T) { t.Log("pass-two") }
`
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "sample_test.go"), []byte(goTest), 0o600); err != nil {
		t.Fatalf("write sample_test.go: %v", err)
	}
}

func checkMinimizedGoTest(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	minRes, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "go test -v ./...",
		Shell:       "sh",
		YieldTimeMS: 20000,
		Raw:         false,
	})
	if err != nil {
		t.Fatalf("ExecCommand go test (minimized) failed: %v", err)
	}
	if !minRes.Exited || minRes.ExitCode == nil || *minRes.ExitCode != 0 {
		t.Fatalf("go test failed: exited=%v code=%v out=%q", minRes.Exited, minRes.ExitCode, minRes.Output)
	}
	if !minRes.Minimized || !minRes.Spilled || minRes.ArtifactURI == "" {
		t.Fatalf("expected Minimized=true Spilled=true ArtifactURI!=empty, got %+v", minRes)
	}
}

func checkRawGoTest(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	rawRes, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "go test -v ./...",
		Shell:       "sh",
		YieldTimeMS: 20000,
		Raw:         true,
	})
	if err != nil {
		t.Fatalf("ExecCommand go test (raw) failed: %v", err)
	}
	if rawRes.Minimized {
		t.Fatalf("expected Minimized=false when Raw=true, got true")
	}
	if !strings.Contains(rawRes.Output, "=== RUN   TestOne") {
		t.Fatalf("expected raw go test verbose output, got %q", rawRes.Output)
	}
}

func checkTokenBudget(t *testing.T, ctx context.Context, mgr *Manager) {
	t.Helper()
	// 3. Token budget cap strictly honored.
	capped, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:             `i=0; while [ $i -lt 300 ]; do echo "budget-line-$i-abcdef0123456789"; i=$((i+1)); done`,
		Shell:           "sh",
		MaxOutputTokens: 100,
		Raw:             true,
	})
	if err != nil {
		t.Fatalf("ExecCommand budget cap failed: %v", err)
	}
	if !capped.Truncated {
		t.Fatalf("expected Truncated=true under MaxOutputTokens=100")
	}
	if len(capped.Output) > 100*budget.ApproxBytesPerToken {
		t.Fatalf("output len %d exceeded max token bytes %d", len(capped.Output), 100*budget.ApproxBytesPerToken)
	}
}

func waitExited(mgr *Manager, sessionID int, interval time.Duration) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, info := range mgr.ActiveSessions() {
			if info.SessionID == sessionID && info.Exited {
				return true
			}
		}
		time.Sleep(interval)
	}
	return false
}

func TestAdmissionCapEvictsOldestFinishedAndRejectsWhenAllRunning(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithMaxSessions(2),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	// Session 1: stays alive for ~500ms, so it outlives the 250ms yield and becomes finished-but-unread.
	s1, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "sleep 0.5; echo done1",
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || s1.Exited {
		t.Fatalf("s1 setup failed: res=%+v err=%v", s1, err)
	}

	// Session 2: stays running until killed.
	s2, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "sleep 30",
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || s2.Exited {
		t.Fatalf("s2 setup failed: res=%+v err=%v", s2, err)
	}

	// Wait for s1 to finish while unread.
	waitExited(mgr, s1.SessionID, 30*time.Millisecond)

	// Session 3 should succeed by evicting finished-but-unread Session 1!
	s3, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "sleep 30",
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || s3.Exited {
		t.Fatalf("s3 should have evicted finished s1, got res=%+v err=%v", s3, err)
	}
	if mgr.ActiveCount() != 2 {
		t.Fatalf("ActiveCount = %d, want 2", mgr.ActiveCount())
	}

	// Session 4 should be rejected because both s2 and s3 are actively running,
	// and the error must list active session IDs.
	_, err = mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "echo blocked-by-cap",
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if !errors.Is(err, ErrSessionCapFull) {
		t.Fatalf("expected ErrSessionCapFull, got %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", s2.SessionID)) || !strings.Contains(err.Error(), fmt.Sprintf("%d", s3.SessionID)) {
		t.Fatalf("cap error %q must list active session IDs %d and %d", err.Error(), s2.SessionID, s3.SessionID)
	}
}

func TestIdleReaperTerminatesExpiredSessions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithIdleTimeout(150*time.Millisecond),
		WithReaperInterval(50*time.Millisecond),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "sleep 30",
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || res.Exited {
		t.Fatalf("expected running session, got res=%+v err=%v", res, err)
	}
	if mgr.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d, want 1", mgr.ActiveCount())
	}

	// Wait for idle reaper to terminate and clean up the idle session.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.ActiveCount() == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("idle session was not reaped within 2s (ActiveCount=%d)", mgr.ActiveCount())
	}

	// Subsequent WriteStdin on reaped session returns ErrSessionNotFound.
	_, err = mgr.WriteStdin(ctx, WriteStdinRequest{SessionID: res.SessionID})
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("WriteStdin on reaped session error = %v, want ErrSessionNotFound", err)
	}
}

func TestIdleReaperPreservesActiveOutputAndOwnerIsolation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	if DefaultIdleTimeout < 30*time.Minute {
		t.Fatalf("DefaultIdleTimeout = %v, want >= 30m for 10m watchdog safety", DefaultIdleTimeout)
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithIdleTimeout(250*time.Millisecond),
		WithReaperInterval(50*time.Millisecond),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	// Emit output every 60ms for ~480ms (> 250ms idleTimeout): stdout activity must keep session alive.
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         "i=0; while [ $i -lt 8 ]; do echo tick-$i; sleep 0.06; i=$((i+1)); done",
		Shell:       "sh",
		YieldTimeMS: 100,
		OwnerChatID: "c_aaaaaaaaaaaa",
	})
	if err != nil || res.Exited {
		t.Fatalf("expected running session, got res=%+v err=%v", res, err)
	}

	// Another chat must not be able to poll or kill chat A's session.
	if _, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   res.SessionID,
		OwnerChatID: "c_bbbbbbbbbbbb",
	}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("cross-chat WriteStdin err = %v, want ErrSessionNotFound", err)
	}
	if got := mgr.ActiveCountFor("c_bbbbbbbbbbbb"); got != 0 {
		t.Fatalf("ActiveCountFor(chatB) = %d, want 0", got)
	}
	if got := mgr.ActiveCountFor("c_aaaaaaaaaaaa"); got != 1 {
		t.Fatalf("ActiveCountFor(chatA) = %d, want 1", got)
	}

	// Sleep past idleTimeout (320ms > 250ms) without polling; stdout ticks must prevent reaping.
	time.Sleep(320 * time.Millisecond)

	poll, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   res.SessionID,
		YieldTimeMS: 2000,
		OwnerChatID: "c_aaaaaaaaaaaa",
	})
	if err != nil {
		t.Fatalf("owner WriteStdin after active output failed (prematurely reaped?): %v", err)
	}
	if !poll.Exited || poll.ExitCode == nil || *poll.ExitCode != 0 {
		t.Fatalf("expected clean exit=0, got %+v", poll)
	}
	if !strings.Contains(poll.Output, "tick-7") {
		t.Fatalf("expected final tick-7 output, got:\n%s", poll.Output)
	}
}

func TestEdgeCasesLifecycleCloseAndWraparound(t *testing.T) {
	t.Parallel()

	t.Run("DefaultShell resolves an allowlisted shell", func(t *testing.T) {
		t.Parallel()
		spec, err := DefaultShell()
		if err != nil {
			t.Fatalf("DefaultShell() failed: %v", err)
		}
		if spec.Name == "" || spec.Binary == "" || spec.Kind == "" {
			t.Fatalf("incomplete ShellSpec: %+v", spec)
		}
	})

	t.Run("PendingBuffer ring wraparound and oversized single write", func(t *testing.T) {
		t.Parallel()
		buf := NewPendingBuffer(16, 16)
		// Fill head (16 bytes) + multiple small writes wrapping tail ring several times.
		_, _ = buf.Write([]byte("0123456789abcdef"))
		for i := range 10 {
			_, _ = buf.Write([]byte(fmt.Sprintf("chunk-%02d--", i)))
		}
		// Single write larger than tailMax (16 bytes).
		_, _ = buf.Write([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"))
		buf.CloseEOF()

		out, elided := buf.Drain()
		if elided <= 0 {
			t.Fatalf("expected elided > 0, got %d", elided)
		}
		if !strings.HasPrefix(out, "0123456789abcdef") {
			t.Fatalf("head corrupted: %q", out)
		}
		if !strings.HasSuffix(out, "UVWXYZ0123456789") {
			t.Fatalf("tail mismatch after oversized write: %q", out)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("invalid UTF-8 after wraparound")
		}
	})

	if runtime.GOOS == "windows" {
		return
	}

	t.Run("Ctrl-C exits quickly when process handles SIGINT", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))
		defer func() { _ = mgr.Close() }()

		res, err := mgr.ExecCommand(context.Background(), ExecRequest{
			Cmd:         "sleep 30",
			Shell:       "sh",
			YieldTimeMS: 250,
		})
		if err != nil || res.Exited {
			t.Fatalf("setup failed: res=%+v err=%v", res, err)
		}

		start := time.Now()
		intRes, err := mgr.WriteStdin(context.Background(), WriteStdinRequest{
			SessionID: res.SessionID,
			Chars:     "\u0003",
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("WriteStdin Ctrl-C failed: %v", err)
		}
		if !intRes.Exited {
			t.Fatalf("expected Exited=true on SIGINT")
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("SIGINT-responsive process took %v to exit, expected fast exit", elapsed)
		}
	})

	t.Run("Ctrl-C with short explicit yield schedules background SIGKILL escalation", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		mgr := New(
			WithArtifactStore(artifact.NewStore(tmp)),
			WithDefaultWorkdir(tmp),
			WithInterruptGrace(400*time.Millisecond),
		)
		defer func() { _ = mgr.Close() }()

		res, err := mgr.ExecCommand(context.Background(), ExecRequest{
			Cmd:         `trap '' INT; while true; do sleep 1; done`,
			Shell:       "sh",
			YieldTimeMS: 250,
		})
		if err != nil || res.Exited {
			t.Fatalf("setup failed: res=%+v err=%v", res, err)
		}

		// Short explicit yield (250ms) < interruptGrace (400ms) returns Exited=false first.
		first, err := mgr.WriteStdin(context.Background(), WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "\u0003",
			YieldTimeMS: 250,
		})
		if err != nil {
			t.Fatalf("short-yield Ctrl-C failed: %v", err)
		}
		if first.Exited {
			t.Fatalf("expected Exited=false before 400ms grace")
		}

		// Subsequent poll sees exit after background escalation kills the process.
		second, err := mgr.WriteStdin(context.Background(), WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "",
			YieldTimeMS: 2000,
		})
		if err != nil {
			t.Fatalf("follow-up poll failed: %v", err)
		}
		if !second.Exited {
			t.Fatalf("expected background escalation to kill process")
		}
	})

	t.Run("RecentFailedCommands caps ring buffer and returns latest entries", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		mgr := New(
			WithArtifactStore(artifact.NewStore(tmp)),
			WithDefaultWorkdir(tmp),
			WithMaxFailedHistory(3),
		)
		defer func() { _ = mgr.Close() }()

		for i := 1; i <= 5; i++ {
			_, err := mgr.ExecCommand(context.Background(), ExecRequest{
				Cmd:   fmt.Sprintf("echo fail-%d; exit %d", i, i),
				Shell: "sh",
			})
			if err != nil {
				t.Fatalf("exec %d failed: %v", i, err)
			}
		}

		all := mgr.RecentFailedCommands(0)
		if len(all) != 3 || all[0].ExitCode != 3 || all[1].ExitCode != 4 || all[2].ExitCode != 5 {
			t.Fatalf("RecentFailedCommands(0) = %+v, want exit codes [3 4 5]", all)
		}
		lastTwo := mgr.RecentFailedCommands(2)
		if len(lastTwo) != 2 || lastTwo[0].ExitCode != 4 || lastTwo[1].ExitCode != 5 {
			t.Fatalf("RecentFailedCommands(2) = %+v, want exit codes [4 5]", lastTwo)
		}
	})

	t.Run("Close is idempotent kills live sessions and blocks new calls", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))

		res, err := mgr.ExecCommand(context.Background(), ExecRequest{
			Cmd:         "sleep 30",
			Shell:       "sh",
			YieldTimeMS: 250,
		})
		if err != nil || res.Exited {
			t.Fatalf("setup failed: res=%+v err=%v", res, err)
		}

		if closeErr := mgr.Close(); closeErr != nil {
			t.Fatalf("first Close failed: %v", closeErr)
		}
		if closeErr := mgr.Close(); closeErr != nil {
			t.Fatalf("second Close failed: %v", closeErr)
		}
		if mgr.ActiveCount() != 0 {
			t.Fatalf("ActiveCount = %d after Close, want 0", mgr.ActiveCount())
		}

		_, err = mgr.ExecCommand(context.Background(), ExecRequest{Cmd: "echo hi", Shell: "sh"})
		if !errors.Is(err, ErrManagerClosed) {
			t.Fatalf("ExecCommand after Close = %v, want ErrManagerClosed", err)
		}
		_, err = mgr.WriteStdin(context.Background(), WriteStdinRequest{SessionID: res.SessionID})
		if !errors.Is(err, ErrManagerClosed) {
			t.Fatalf("WriteStdin after Close = %v, want ErrManagerClosed", err)
		}
	})

	t.Run("canceled context cleans up child process and detached grandchild respects EOFDrainGrace", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))
		defer func() { _ = mgr.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := mgr.ExecCommand(ctx, ExecRequest{
			Cmd:         "sleep 30",
			Shell:       "sh",
			YieldTimeMS: 5000,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if mgr.ActiveCount() != 0 {
			t.Fatalf("ActiveCount = %d after canceled ExecCommand, want 0", mgr.ActiveCount())
		}

		// Detached grandchild holding stdout open must not hang past EOFDrainGrace.
		start := time.Now()
		res, err := mgr.ExecCommand(context.Background(), ExecRequest{
			Cmd:         `(sleep 5 &) ; echo FAST_EXIT`,
			Shell:       "sh",
			YieldTimeMS: 2000,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("detached grandchild exec failed: %v", err)
		}
		if !res.Exited || !strings.Contains(res.Output, "FAST_EXIT") {
			t.Fatalf("unexpected result: %+v", res)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("detached grandchild hung for %v, expected <= 1.5s", elapsed)
		}
	})
}

type racerOutcome struct {
	res ExecResult
	err error
}

func spawnTrialSessions(ctx context.Context, mgr *Manager, numTrials, wantExitCode int) ([]int, []string, error) {
	ids := make([]int, numTrials)
	markers := make([]string, numTrials)
	spawnErrs := make([]error, numTrials)
	var spawnWG sync.WaitGroup
	for i := range numTrials {
		marker := fmt.Sprintf("FINAL_CONCURRENT_MARKER_%02d_PAYLOAD", i)
		markers[i] = marker
		spawnWG.Go(func() {
			res, err := mgr.ExecCommand(ctx, ExecRequest{
				Cmd:         fmt.Sprintf("read line; printf '%s\\n'; exit %d", marker, wantExitCode),
				Shell:       "sh",
				YieldTimeMS: 250,
			})
			if err != nil {
				spawnErrs[i] = fmt.Errorf("trial %d ExecCommand: %w", i, err)
				return
			}
			if res.Exited {
				spawnErrs[i] = fmt.Errorf("trial %d exited early during ExecCommand (output=%q)", i, res.Output)
				return
			}
			ids[i] = res.SessionID
		})
	}
	spawnWG.Wait()
	for _, err := range spawnErrs {
		if err != nil {
			return ids, markers, err
		}
	}
	return ids, markers, nil
}

func runPollRacers(ctx context.Context, mgr *Manager, sessionID, pollRacers int) []racerOutcome {
	outcomes := make([]racerOutcome, pollRacers+1)

	var launched sync.WaitGroup
	var done sync.WaitGroup
	for r := range pollRacers {
		launched.Add(1)
		done.Add(1)
		go func(slot int) {
			defer done.Done()
			launched.Done()
			res, err := mgr.WriteStdin(ctx, WriteStdinRequest{
				SessionID:   sessionID,
				Chars:       "",
				YieldTimeMS: 5000,
			})
			outcomes[slot] = racerOutcome{res: res, err: err}
		}(r)
	}
	launched.Wait()
	// Yield briefly so the polling goroutines reach waitForExitOrYield
	// before stdin triggers process exit.
	time.Sleep(40 * time.Millisecond)

	triggerRes, triggerErr := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   sessionID,
		Chars:       "go\n",
		YieldTimeMS: 5000,
	})
	outcomes[pollRacers] = racerOutcome{res: triggerRes, err: triggerErr}
	done.Wait()
	return outcomes
}

func checkRacerResults(t *testing.T, trial, sessionID int, marker string, outcomes []racerOutcome, wantExitCode int) {
	t.Helper()
	markerHits := 0
	exitedHits := 0
	for slot, o := range outcomes {
		if o.err != nil {
			if !errors.Is(o.err, ErrSessionNotFound) {
				t.Fatalf("trial %d racer %d unexpected error: %v", trial, slot, o.err)
			}
			continue
		}
		if !o.res.Exited {
			t.Fatalf("trial %d racer %d got Exited=false on exited session", trial, slot)
		}
		if o.res.ExitCode == nil || *o.res.ExitCode != wantExitCode {
			t.Fatalf("trial %d racer %d ExitCode=%v, want %d", trial, slot, o.res.ExitCode, wantExitCode)
		}
		exitedHits++
		if strings.Contains(o.res.Output, marker) {
			markerHits++
		}
	}
	if exitedHits < 2 {
		t.Fatalf("trial %d: expected multiple concurrent finalizers, got exitedHits=%d", trial, exitedHits)
	}
	if markerHits != 1 {
		t.Fatalf("trial %d (session %d): marker %q observed by %d callers (exitedHits=%d), want exactly 1", trial, sessionID, marker, markerHits, exitedHits)
	}
}

func checkRecentFailures(t *testing.T, mgr *Manager, markers []string, wantExitCode int) {
	t.Helper()
	// Every failed session must have recorded its failure once with the marker summary intact.
	failed := mgr.RecentFailedCommands(len(markers) + 5)
	if len(failed) != len(markers) {
		t.Fatalf("RecentFailedCommands count = %d, want %d", len(failed), len(markers))
	}
	seenSummaries := make(map[string]bool, len(markers))
	for _, fc := range failed {
		if fc.ExitCode != wantExitCode {
			t.Fatalf("failed command ExitCode = %d, want %d", fc.ExitCode, wantExitCode)
		}
		seenSummaries[fc.Summary] = true
	}
	for _, marker := range markers {
		if !seenSummaries[marker] {
			t.Fatalf("RecentFailedCommands missing summary for marker %q (got %+v)", marker, failed)
		}
	}
}

// TestConcurrentWriteStdinFinalizationPreservesOutput attacks the concurrent
// finalization seam on Manager.WriteStdin: when multiple callers are already
// waiting on a live session and it writes a known marker and exits, all
// callers wake simultaneously and race into finalizeExitedSession. Exactly one
// caller must receive the complete marker output (never dropped across all
// callers), the non-zero exit must be recorded with the marker summary, and
// zero races or panics may occur.
func TestConcurrentWriteStdinFinalizationPreservesOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("posix shell integration test")
	}

	const (
		numTrials    = 6
		pollRacers   = 24
		wantExitCode = 7
	)

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithMaxSessions(numTrials+2),
	)
	t.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()

	// Spawn interactive sessions in parallel so total setup is ~250ms.
	ids, markers, spawnErr := spawnTrialSessions(ctx, mgr, numTrials, wantExitCode)
	if spawnErr != nil {
		t.Fatal(spawnErr)
	}

	// For each session, park pollRacers concurrent WriteStdin callers on the live
	// session so they all pass acquireSession and block on exitedCh, then send a
	// newline to trigger output + exit so all callers race into finalization.
	for i, sessionID := range ids {
		outcomes := runPollRacers(ctx, mgr, sessionID, pollRacers)
		checkRacerResults(t, i, sessionID, markers[i], outcomes, wantExitCode)
	}

	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d after concurrent finalization, want 0", mgr.ActiveCount())
	}

	checkRecentFailures(t, mgr, markers, wantExitCode)

	// Deterministic premature-close and output-loss check:
	// A session exits while a brief subshell writes LATE_EOF_MARKER within
	// EOFDrainGrace (250ms). Caller A begins finalizing with a live context,
	// and while Caller A is inside EOFDrainGrace, Caller B calls WriteStdin
	// with an already-canceled context. Caller B must not prematurely close
	// pipeR or steal finalization from Caller A.
	t.Run("canceled concurrent caller during EOF grace cannot close pipeR or drop late output", func(t *testing.T) {
		t.Parallel()

		tmp := t.TempDir()
		mgr := New(WithArtifactStore(artifact.NewStore(tmp)), WithDefaultWorkdir(tmp))
		defer func() { _ = mgr.Close() }()
		ctx := context.Background()

		const lateMarker = "LATE_EOF_CONCURRENT_MARKER_98765"
		triggerFile := filepath.Join(tmp, "late_eof_trigger")
		res, err := mgr.ExecCommand(ctx, ExecRequest{
			Cmd:         fmt.Sprintf("while [ ! -f %q ]; do sleep 0.02; done; (sleep 0.10; printf '%s\\n') & exit 0", triggerFile, lateMarker),
			Shell:       "sh",
			YieldTimeMS: 250,
		})
		if err != nil || res.Exited {
			t.Fatalf("late-eof setup failed: res=%+v err=%v", res, err)
		}
		if err := os.WriteFile(triggerFile, []byte("go"), 0o600); err != nil {
			t.Fatalf("write trigger file: %v", err)
		}

		// Wait until the main shell exits while the subshell still holds stdout open.
		waitExited(mgr, res.SessionID, 10*time.Millisecond)

		var resA ExecResult
		var errA error
		doneA := make(chan struct{})
		go func() {
			defer close(doneA)
			resA, errA = mgr.WriteStdin(ctx, WriteStdinRequest{
				SessionID:   res.SessionID,
				Chars:       "",
				YieldTimeMS: 250,
			})
		}()

		// Give Caller A time to enter finalizeExitedSession and wait in EOFDrainGrace.
		time.Sleep(25 * time.Millisecond)

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		resB, errB := mgr.WriteStdin(canceledCtx, WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "",
			YieldTimeMS: 250,
		})

		<-doneA
		if errA != nil {
			t.Fatalf("Caller A unexpected error: %v", errA)
		}
		if !resA.Exited {
			t.Fatalf("Caller A expected Exited=true")
		}
		if errB != nil && !errors.Is(errB, ErrSessionNotFound) && !errors.Is(errB, context.Canceled) {
			t.Fatalf("Caller B unexpected error: %v", errB)
		}

		hits := 0
		if strings.Contains(resA.Output, lateMarker) {
			hits++
		}
		if errB == nil && strings.Contains(resB.Output, lateMarker) {
			hits++
		}
		if hits != 1 {
			t.Fatalf("late marker %q observed %d times (resA=%q, resB=%q, errB=%v), want exactly 1",
				lateMarker, hits, resA.Output, resB.Output, errB)
		}
	})
}

// TestCtrlCEscalatesWhenContextCanceled verifies that when the caller's context
// cancels during the SIGINT grace period of WriteStdin("\u0003"), the manager
// still schedules the background SIGKILL escalation timer so a SIGINT-ignoring
// process terminates after interruptGrace rather than lingering until idle reap.
func TestCtrlCEscalatesWhenContextCanceled(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix signal escalation test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithInterruptGrace(400*time.Millisecond),
		WithIdleTimeout(5*time.Minute),
	)
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()

	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         `trap '' INT; echo TRAPPED; while true; do sleep 1; done`,
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || res.Exited || res.SessionID < 1 {
		t.Fatalf("setup failed: res=%+v err=%v", res, err)
	}

	// Ensure the trap is installed before sending SIGINT.
	out := res.Output
	for !strings.Contains(out, "TRAPPED") {
		p, pollErr := mgr.WriteStdin(ctx, WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "",
			YieldTimeMS: 250,
		})
		if pollErr != nil || p.Exited {
			t.Fatalf("waiting for TRAPPED failed: res=%+v err=%v", p, pollErr)
		}
		out += p.Output
	}

	// Send Ctrl-C with a context that cancels before the 400ms interruptGrace.
	cancelCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	_, err = mgr.WriteStdin(cancelCtx, WriteStdinRequest{
		SessionID: res.SessionID,
		Chars:     "\u0003",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WriteStdin Ctrl-C with short context error = %v, want context.DeadlineExceeded", err)
	}

	// Background escalation must still SIGKILL the SIGINT-ignoring process after ~400ms.
	pollRes, err := mgr.WriteStdin(ctx, WriteStdinRequest{
		SessionID:   res.SessionID,
		Chars:       "",
		YieldTimeMS: 2000,
	})
	if err != nil {
		t.Fatalf("follow-up poll after canceled Ctrl-C failed: %v", err)
	}
	if !pollRes.Exited {
		t.Fatalf("SIGINT-ignoring process remained alive after canceled Ctrl-C; expected background SIGKILL escalation")
	}
	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d after escalation, want 0", mgr.ActiveCount())
	}
}

func checkCanceledTrial(t *testing.T, ctx context.Context, mgr *Manager, tmp string, trial int) {
	t.Helper()
	marker := fmt.Sprintf("PATH1_LATE_FLUSH_MARKER_TRIAL_%02d_MUST_NOT_DROP", trial)
	triggerFile := filepath.Join(tmp, fmt.Sprintf("path1_trigger_%d", trial))
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         fmt.Sprintf("while [ ! -f %q ]; do sleep 0.02; done; (sleep 0.10; printf '%s\\n') & exit 0", triggerFile, marker),
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || res.Exited || res.SessionID < 1 {
		t.Fatalf("trial %d setup failed: res=%+v err=%v", trial, res, err)
	}
	if err := os.WriteFile(triggerFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("trial %d write trigger file: %v", trial, err)
	}

	// Wait until main shell exits while the subshell still holds stdout open.
	if !waitExited(mgr, res.SessionID, 10*time.Millisecond) {
		t.Fatalf("trial %d: main shell did not exit before deadline", trial)
	}

	// Already-canceled caller arrives first (and races a live caller launched right after).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	var canceledRes, liveRes ExecResult
	var canceledErr, liveErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		canceledRes, canceledErr = mgr.WriteStdin(canceledCtx, WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "",
			YieldTimeMS: 250,
		})
	})
	wg.Go(func() {
		time.Sleep(5 * time.Millisecond)
		liveRes, liveErr = mgr.WriteStdin(ctx, WriteStdinRequest{
			SessionID:   res.SessionID,
			Chars:       "",
			YieldTimeMS: 1000,
		})
	})
	wg.Wait()

	if !errors.Is(canceledErr, context.Canceled) {
		t.Fatalf("trial %d: canceled caller err = %v (res=%+v), want context.Canceled", trial, canceledErr, canceledRes)
	}
	if canceledRes.Exited {
		t.Fatalf("trial %d: canceled caller must not finalize session (got Exited=true)", trial)
	}
	if liveErr != nil {
		t.Fatalf("trial %d: live caller unexpected error: %v", trial, liveErr)
	}
	if !liveRes.Exited || liveRes.ExitCode == nil || *liveRes.ExitCode != 0 {
		t.Fatalf("trial %d: live caller unexpected exit state: res=%+v", trial, liveRes)
	}
	if !strings.Contains(liveRes.Output, marker) {
		t.Fatalf("trial %d: live caller missing late-flushed marker %q; got output=%q", trial, marker, liveRes.Output)
	}
}

// TestAlreadyCanceledCtxDoesNotStealFinalizationOrDropOutput attacks Path 1:
// Property: When a session has exited while a subshell flushes final bytes within
// EOFDrainGrace, an already-canceled WriteStdin caller MUST return context.Canceled
// without claiming finalization, removing the session, or closing pipeR, so a live
// caller observes 100% of the late-flushed marker.
// Seam: Manager.ExecCommand and Manager.WriteStdin.
// Fault detected: Missing ctx.Err() guard before finalizeExitedSession / waitForExitOrYield
// letting an already-canceled caller win claimFinalize(), abort EOFDrainGrace, close pipeR
// prematurely, and permanently drop final output across all callers.
func TestAlreadyCanceledCtxDoesNotStealFinalizationOrDropOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix subshell late-flush timing test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithIdleTimeout(5*time.Minute),
	)
	t.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()

	const numTrials = 3
	for trial := range numTrials {
		checkCanceledTrial(t, ctx, mgr, tmp, trial)
	}

	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d after Path 1 trials, want 0", mgr.ActiveCount())
	}

	t.Run("waitForExitOrYield rejects already-canceled ctx even when exitedCh is closed", func(t *testing.T) {
		t.Parallel()
		exitedCh := make(chan struct{})
		close(exitedCh)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		exited, waitErr := waitForExitOrYield(canceledCtx, exitedCh, time.Second)
		if exited {
			t.Fatalf("waitForExitOrYield returned exited=true for already-canceled ctx")
		}
		if !errors.Is(waitErr, context.Canceled) {
			t.Fatalf("waitForExitOrYield err = %v, want context.Canceled", waitErr)
		}
	})
}

func checkMidGraceTrial(t *testing.T, ctx context.Context, mgr *Manager, tmp string, trial int) {
	t.Helper()
	marker := fmt.Sprintf("PATH2_MID_GRACE_CANCEL_MARKER_%02d_MUST_NOT_DROP", trial)
	triggerFile := filepath.Join(tmp, fmt.Sprintf("path2_trigger_%d", trial))
	res, err := mgr.ExecCommand(ctx, ExecRequest{
		Cmd:         fmt.Sprintf("while [ ! -f %q ]; do sleep 0.02; done; (sleep 0.10; printf '%s\\n') & exit 0", triggerFile, marker),
		Shell:       "sh",
		YieldTimeMS: 250,
	})
	if err != nil || res.Exited || res.SessionID < 1 {
		t.Fatalf("trial %d setup failed: res=%+v err=%v", trial, res, err)
	}
	if err := os.WriteFile(triggerFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("trial %d write trigger file: %v", trial, err)
	}

	// Wait until main shell exits while the subshell still holds stdout open (~100ms).
	if !waitExited(mgr, res.SessionID, 10*time.Millisecond) {
		t.Fatalf("trial %d: main shell did not exit before deadline", trial)
	}

	// Live at entry, cancels 15ms into the 250ms EOFDrainGrace.
	shortCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
	finRes, finErr := mgr.WriteStdin(shortCtx, WriteStdinRequest{
		SessionID:   res.SessionID,
		Chars:       "",
		YieldTimeMS: 250,
	})
	cancel()

	if finErr != nil {
		t.Fatalf("trial %d: WriteStdin returned unexpected error: %v", trial, finErr)
	}
	if !finRes.Exited || finRes.ExitCode == nil || *finRes.ExitCode != 0 {
		t.Fatalf("trial %d: unexpected exit state: res=%+v", trial, finRes)
	}
	if !strings.Contains(finRes.Output, marker) {
		t.Fatalf("trial %d: missing marker %q after mid-EOFDrainGrace ctx cancel; got output=%q", trial, marker, finRes.Output)
	}
}

// TestLiveCtxCancelingMidEOFGracePreservesFinalOutput attacks Path 2:
// Property: Once a live caller enters finalizeExitedSession and wins finalization,
// caller context cancellation mid-EOFDrainGrace MUST NOT abort the bounded EOFDrainGrace
// wait or close pipeR prematurely; final output flushed within 250ms is preserved in full.
// Seam: Manager.ExecCommand and Manager.WriteStdin.
// Fault detected: Passing caller ctx to waitForEOFGrace causes <-ctx.Done() at 15ms to
// abort draining, close pipeR mid-read, and return (Exited=true, Output="", err=nil).
func TestLiveCtxCancelingMidEOFGracePreservesFinalOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix subshell late-flush timing test")
	}

	tmp := t.TempDir()
	mgr := New(
		WithArtifactStore(artifact.NewStore(tmp)),
		WithDefaultWorkdir(tmp),
		WithIdleTimeout(5*time.Minute),
	)
	t.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()

	const numTrials = 3
	for trial := range numTrials {
		checkMidGraceTrial(t, ctx, mgr, tmp, trial)
	}

	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d after Path 2 trials, want 0", mgr.ActiveCount())
	}

	t.Run("waitForEOFGrace unblocks promptly on manager stop channel", func(t *testing.T) {
		t.Parallel()
		stopCh := make(chan struct{})
		eofCh := make(chan struct{})
		go func() {
			time.Sleep(15 * time.Millisecond)
			close(stopCh)
		}()
		start := time.Now()
		waitForEOFGrace(stopCh, eofCh, 5*time.Second)
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("waitForEOFGrace did not unblock on stopCh; took %v", elapsed)
		}
	})
}

// TestWithArtifactSessionPrefixSanitization attacks artifact prefix validation:
// Property: For any adversarial prefix (embedded "..", dot-only, punctuation-only, or
// exceeding 120 bytes), WithArtifactSessionPrefix MUST sanitize or fall back to "exec"
// so spilling large (>16 KiB) output always produces a valid artifact://N URI whose
// contents round-trip losslessly through artifact.Store.Read.
// Seam: New(WithArtifactStore, WithArtifactSessionPrefix), ExecCommand, artifact.Store.Read.
// Fault detected: sanitizeArtifactPrefix allowing embedded ".." or >120 byte prefixes
// causes artifact.ProcessCommandOutput to fail validateSessionID and silently skip spilling.
func TestWithArtifactSessionPrefixSanitization(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}

	cases := []struct {
		name   string
		prefix string
	}{
		{name: "embedded_dotdot", prefix: "bad..prefix"},
		{name: "slash_separated_dotdot", prefix: "a/./.b"},
		{name: "traversal_dotdot", prefix: "../escape"},
		{name: "single_dot", prefix: "."},
		{name: "double_dot", prefix: ".."},
		{name: "overlong_200", prefix: strings.Repeat("a", 200)},
		{name: "overlong_127", prefix: strings.Repeat("d", 127)},
		{name: "overlong_121", prefix: strings.Repeat("b", 121)},
		{name: "exact_max_120", prefix: strings.Repeat("c", 120)},
		{name: "empty", prefix: ""},
		{name: "symbols_only", prefix: "///$$$***"},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			store := artifact.NewStore(tmp)
			mgr := New(
				WithArtifactStore(store),
				WithArtifactSessionPrefix(tc.prefix),
				WithDefaultWorkdir(tmp),
			)
			defer func() { _ = mgr.Close() }()

			startSentinel := "PREFIX_SPILL_START_" + tc.name
			endSentinel := "PREFIX_SPILL_END_" + tc.name
			// Emit >20 KiB so artifact.ProcessCommandOutput spills to disk.
			cmd := fmt.Sprintf("printf '%s\\n'; i=0; while [ $i -lt 500 ]; do printf 'line_%%04d_abcdefghijklmnopqrstuvwxyz0123456789\\n' \"$i\"; i=$((i+1)); done; printf '%s\\n'", startSentinel, endSentinel)

			res, err := mgr.ExecCommand(ctx, ExecRequest{
				Cmd:         cmd,
				Shell:       "sh",
				YieldTimeMS: 10000,
			})
			if err != nil {
				t.Fatalf("ExecCommand failed: %v", err)
			}
			if !res.Exited || res.ExitCode == nil || *res.ExitCode != 0 {
				t.Fatalf("unexpected exit state: %+v", res)
			}
			if !res.Spilled || !strings.HasPrefix(res.ArtifactURI, "artifact://") {
				t.Fatalf("expected clean artifact spill for prefix %q, got Spilled=%v ArtifactURI=%q", tc.prefix, res.Spilled, res.ArtifactURI)
			}

			artID, convErr := strconv.Atoi(strings.TrimPrefix(res.ArtifactURI, "artifact://"))
			if convErr != nil {
				t.Fatalf("invalid ArtifactURI %q: %v", res.ArtifactURI, convErr)
			}
			raw, readErr := store.Read(artID)
			if readErr != nil {
				t.Fatalf("store.Read(%d) failed: %v", artID, readErr)
			}
			content := string(raw)
			if !strings.Contains(content, startSentinel) || !strings.Contains(content, endSentinel) {
				t.Fatalf("spilled artifact missing sentinels (%q / %q)", startSentinel, endSentinel)
			}
		})
	}
}
