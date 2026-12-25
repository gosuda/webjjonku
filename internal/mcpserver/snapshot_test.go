package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/workspace"
)

// slowGitProgram builds a git that waits, see testdata/slowgit.
var slowGitProgram = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "webjjonku-slowgit-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	name := filepath.Join(dir, "git")
	if out, err := exec.Command("go", "build", "-o", name, "./testdata/slowgit").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, out)
	}
	return os.ReadFile(name)
})

type slow struct {
	t    *testing.T
	gate string
}

// slowGit makes `git add` wait until finish.
func slowGit(t *testing.T) slow {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	program, err := slowGitProgram()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), program, 0o700); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "go")
	t.Setenv("REAL_GIT", git)
	t.Setenv("SLOW_GIT", gate)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	g := slow{t, gate}
	t.Cleanup(g.finish)
	return g
}

func (g slow) finish() {
	if err := os.WriteFile(g.gate, nil, 0o600); err != nil {
		g.t.Error(err)
	}
}

// again makes the next `git add` wait.
func (g slow) again() {
	g.t.Helper()
	for _, file := range []string{g.gate, g.gate + ".turns"} {
		if err := os.Remove(file); err != nil {
			g.t.Fatal(err)
		}
	}
}

// started waits until Git reads the files.
func (g slow) started() {
	g.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(g.gate + ".turns"); err == nil {
			return
		}
		if time.Now().After(deadline) {
			g.t.Fatal("no snapshot started")
		}
	}
}

func (g slow) runs() bool {
	before, _ := os.ReadFile(g.gate + ".turns")
	time.Sleep(time.Second)
	after, _ := os.ReadFile(g.gate + ".turns")
	return !slices.Equal(before, after)
}

// within fails the test when do needs longer than a person or another program waits.
func within(t *testing.T, limit time.Duration, what string, do func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); do() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s waited for Git", what)
	}
}

func largeRepository(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "large")
	initGitRepoForChatTest(t, repo, map[string]string{"a.txt": "one\n"})
	return repo
}

func TestALargeRepositoryDoesNotDelayAStart(t *testing.T) {
	repo := largeRepository(t)
	git := slowGit(t)
	cfg := config.Default()
	cfg.Roots, cfg.AllowWrite, cfg.AllowShell = []string{repo}, true, true

	var rt *Runtime
	within(t, 10*time.Second, "the start", func() {
		var err error
		if rt, err = NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg}); err != nil {
			t.Error(err)
		}
	})
	defer rt.Close()
	git.started()

	// A change waits for the snapshot, because show_diff compares with it.
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const chat = "c_000000000071"
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		callMCPTool(t, t.Context(), cs, "write_file", map[string]any{"chat_id": chat, "path": "b.txt", "content": "two\n"})
	}()
	select {
	case <-wrote:
		t.Error("a file changed before the snapshot was complete")
	case <-time.After(500 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); err == nil {
		t.Error("the file is there before the snapshot was complete")
	}
	git.finish()
	<-wrote
	diff := callMCPTool(t, t.Context(), cs, "show_diff", map[string]any{"chat_id": chat, "since": "project_open"})
	if text := firstTextContent(t, diff); !strings.Contains(text, "b.txt") {
		t.Fatalf("the change is not in the diff: %s", text)
	}
}

func TestALargeRepositoryDoesNotDelayAnAttach(t *testing.T) {
	repo := largeRepository(t)
	git := slowGit(t)
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: config.Default()})
	if err != nil {
		t.Fatal(err)
	}
	within(t, 4*time.Second, "the attach", func() {
		if _, err := rt.AttachMount(t.Context(), workspace.Mount{Root: repo}); err != nil {
			t.Error(err)
		}
	})
	git.started()
	within(t, 4*time.Second, "the stop", func() {
		if err := rt.Close(); err != nil {
			t.Error(err)
		}
	})
}

// largeSecondFolder returns a runtime whose main folder has no repository. The first
// change in the other folder starts the first snapshot of its repository.
func largeSecondFolder(t *testing.T, change ...func(*config.Config)) (rt *Runtime, repo string, git slow) {
	t.Helper()
	repo = largeRepository(t)
	git = slowGit(t)
	plain, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Roots, cfg.ActiveRoot, cfg.AllowWrite, cfg.AllowShell = []string{plain, repo}, plain, true, true
	for _, c := range change {
		c(cfg)
	}
	rt, err = NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, repo, git
}

func unchanged(t *testing.T, repo string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); err == nil {
		t.Error("a new file is there")
	}
	if data, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(data) != "one\n" {
		t.Errorf("a.txt = %q, %v", data, err)
	}
}

func TestACallOfAClientThatLeftChangesNothing(t *testing.T) {
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan struct{})
	go func() {
		defer close(left)
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "write_file", Arguments: map[string]any{
			"chat_id": "c_000000000072", "path": filepath.Join(repo, "b.txt"), "content": "two\n",
		}})
	}()
	git.started()
	leave()
	<-left
	time.Sleep(500 * time.Millisecond) // the server gets to know it
	if !git.runs() {
		t.Error("the snapshot stopped with its first client")
	}
	git.finish()
	time.Sleep(3 * time.Second)
	unchanged(t, repo)
}

func TestAStopEndsAWaitingChange(t *testing.T) {
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	answer := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "write_file", Arguments: map[string]any{
			"chat_id": "c_000000000073", "path": filepath.Join(repo, "b.txt"), "content": "two\n",
		}})
		answer <- res
	}()
	git.started()
	within(t, 4*time.Second, "the stop", func() {
		if err := rt.Close(); err != nil {
			t.Error(err)
		}
	})
	within(t, 4*time.Second, "the call", func() {
		if res := <-answer; res == nil || !res.IsError {
			t.Errorf("answer = %+v", res)
		}
	})
	if git.runs() {
		t.Error("a git process still runs")
	}
	unchanged(t, repo)
}
