package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/transport"
	"gosuda.org/webjjonku/internal/workspace"
)

const waitingChat = "c_000000000090"

func realGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(os.Getenv("REAL_GIT"), args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// A folder can get its repository later. Its first snapshot is then a second try, and a
// change during it would be in the snapshot and in no diff.
func TestAChangeWaitsForTheSnapshotOfANewRepository(t *testing.T) {
	limitWait(t, 20*time.Second)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := slowGit(t)
	cfg := config.Default()
	cfg.Roots, cfg.AllowWrite = []string{folder}, true
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	write := func(name string) string {
		return firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_file", map[string]any{"chat_id": waitingChat, "path": name, "content": "two\n"}))
	}
	if text := write("a.txt"); strings.Contains(text, "not ready yet") {
		t.Fatalf("a folder without a repository: %s", text)
	}
	realGit(t, folder, "init", "-q")
	snapshotWait = 500 * time.Millisecond
	if text := write("b.txt"); !strings.Contains(text, "not ready yet") {
		t.Errorf("a change went ahead of the snapshot: %s", text)
	}
	git.finish()
	snapshotWait = 20 * time.Second
	write("b.txt")
	diff := callMCPTool(t, t.Context(), cs, "show_diff", map[string]any{"chat_id": waitingChat, "since": "project_open"})
	if text := firstTextContent(t, diff); !strings.Contains(text, "b.txt") {
		t.Errorf("the change is not in the diff: %s", text)
	}
}

func TestAClosedFolderNeedsNoSnapshot(t *testing.T) {
	limitWait(t, 20*time.Second)
	repo := largeRepository(t)
	inner := filepath.Join(repo, "web")
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SLOW_GIT_IN", repo)
	git := slowGit(t)
	cfg := config.Default()
	cfg.AllowWrite = true
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	outer, err := rt.AttachMount(t.Context(), workspace.Mount{Root: repo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.AttachMount(t.Context(), workspace.Mount{Root: inner}); err != nil {
		t.Fatal(err)
	}
	git.started()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	written := make(chan string, 1)
	go func() {
		written <- firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_file", map[string]any{
			"chat_id": waitingChat, "path": filepath.Join(inner, "b.txt"), "content": "two\n",
		}))
	}()
	time.Sleep(300 * time.Millisecond)
	if err := rt.DetachMount(t.Context(), outer.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-written:
	case <-time.After(8 * time.Second):
		t.Error("a change in the folder that is open waits for the closed one")
	}
	if _, err := os.Stat(filepath.Join(inner, "b.txt")); err != nil {
		t.Error(err)
	}
	if git.runs() {
		t.Error("Git still reads the closed folder")
	}
}

// A person can change files, permissions, and folders while a change waits. So the change
// checks everything again after the wait.
func TestAChangeChecksEverythingAgainAfterTheWait(t *testing.T) {
	for name, tc := range map[string]struct {
		tool    string
		args    func(repo, tag string) map[string]any
		person  func(t *testing.T, rt *Runtime, repo string)
		changed string // the content of a.txt at the end
	}{
		"the shell is off": {"exec_command", func(repo, _ string) map[string]any {
			return map[string]any{"workdir": repo, "cmd": "echo two > b.txt"}
		}, func(t *testing.T, rt *Runtime, _ string) {
			if _, err := rt.UpdateConfig(func(cfg *config.Config) error { cfg.AllowShell = false; return nil }); err != nil {
				t.Error(err)
			}
		}, "one\n"},
		"changes are off": {"write_file", func(repo, _ string) map[string]any {
			return map[string]any{"path": filepath.Join(repo, "b.txt"), "content": "two\n"}
		}, func(t *testing.T, rt *Runtime, _ string) {
			if _, err := rt.UpdateConfig(func(cfg *config.Config) error { cfg.AllowWrite = false; return nil }); err != nil {
				t.Error(err)
			}
		}, "one\n"},
		"the folder is closed": {"exec_command", func(repo, _ string) map[string]any {
			return map[string]any{"workdir": repo, "cmd": "echo two > b.txt"}
		}, func(t *testing.T, rt *Runtime, repo string) {
			for _, m := range rt.Workspace().Mounts() {
				if m.Root == repo {
					if err := rt.DetachMount(t.Context(), m.ID); err != nil {
						t.Error(err)
					}
				}
			}
		}, "one\n"},
		"write_file and a new version of the file": {"write_file", func(repo, tag string) map[string]any {
			return map[string]any{"path": filepath.Join(repo, "a.txt"), "content": "two\n", "expected_tag": tag}
		}, saves, "of the person\n"},
		"edit and a new version of the file": {"edit", func(repo, tag string) map[string]any {
			return map[string]any{"input": "[" + filepath.Join(repo, "a.txt") + "#" + tag + "]\nPUT 1:\n+two\n"}
		}, saves, "of the person\n"},
	} {
		t.Run(name, func(t *testing.T) {
			limitWait(t, 20*time.Second)
			rt, repo, git := largeSecondFolder(t)
			cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
			defer cleanup()
			read := firstTextContent(t, callMCPTool(t, t.Context(), cs, "read_file", map[string]any{"chat_id": waitingChat, "path": filepath.Join(repo, "a.txt")}))
			header, _, _ := strings.Cut(read, "]")
			_, tag, _ := strings.Cut(header, "#")
			args := tc.args(repo, tag)
			args["chat_id"] = waitingChat
			answer := make(chan *mcp.CallToolResult, 1)
			go func() { answer <- callMCPTool(t, t.Context(), cs, tc.tool, args) }()
			git.started()
			tc.person(t, rt, repo)
			git.finish()
			res := <-answer
			if text := firstTextContent(t, res); !res.IsError || strings.Contains(text, "look") {
				t.Errorf("error %v: %s", res.IsError, text)
			}
			if _, err := os.Stat(filepath.Join(repo, "b.txt")); err == nil {
				t.Error("a new file is there")
			}
			if data, err := os.ReadFile(filepath.Join(repo, "a.txt")); err != nil || string(data) != tc.changed {
				t.Errorf("a.txt = %q, %v", data, err)
			}
		})
	}
}

func saves(t *testing.T, _ *Runtime, repo string) {
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("of the person\n"), 0o600); err != nil {
		t.Error(err)
	}
}

// A web app gives up after some time and calls again. Its first call must not run then.
func TestACallOfAWebAppThatLeftChangesNothing(t *testing.T) {
	limitWait(t, 20*time.Second)
	rt, repo, git := largeSecondFolder(t)
	engine, err := auth.NewEngine(auth.Options{ConfigDir: t.TempDir(), AuthConfig: config.Default().Auth})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	server, err := transport.NewServer(transport.Config{Auth: engine, InitialMCPServer: rt.Server()})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(server.Handler())
	defer web.Close()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "write_file", "arguments": map[string]any{"chat_id": waitingChat, "path": filepath.Join(repo, "b.txt"), "content": "two\n"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, web.URL+"/mcp", strings.NewReader(string(body)))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+engine.BearerKey())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %s", resp.Status)
		}
		return nil
	}
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { left <- call(ctx) }()
	git.started()
	leave()
	if err := <-left; ctx.Err() == nil || err == nil {
		t.Fatalf("the call ended with %v", err)
	}
	time.Sleep(500 * time.Millisecond) // the server gets to know it
	git.finish()
	time.Sleep(3 * time.Second)
	unchanged(t, repo)
	if err := call(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); err != nil {
		t.Error(err)
	}
}

// The advice is to try again, so a second try must get no warning about a loop.
func TestASecondTryIsNoLoop(t *testing.T) {
	limitWait(t, 200*time.Millisecond)
	rt, repo, _ := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	for range 3 {
		text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_file", map[string]any{
			"chat_id": waitingChat, "path": filepath.Join(repo, "b.txt"), "content": "two\n",
		}))
		if !strings.Contains(text, "not ready yet") || strings.Contains(text, "LOOP") {
			t.Errorf("the answer is: %s", text)
		}
	}
}

// Input can make a command change files, so it waits like a new command.
func TestInputForACommandWaitsForASnapshot(t *testing.T) {
	limitWait(t, time.Second)
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	started := firstTextContent(t, callMCPTool(t, t.Context(), cs, "exec_command", map[string]any{
		"chat_id": waitingChat, "cmd": "cat", "yield_time_ms": 250,
	}))
	var id int
	if _, after, ok := strings.Cut(started, "session_id="); !ok {
		t.Fatalf("no command runs: %s", started)
	} else if _, err := fmt.Sscan(after, &id); err != nil {
		t.Fatal(err)
	}
	callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": waitingChat, "path": repo})
	git.started()
	input := func(chars string) string {
		return firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_stdin", map[string]any{
			"chat_id": waitingChat, "session_id": id, "chars": chars, "yield_time_ms": 250,
		}))
	}
	if text := input("b.txt\n"); !strings.Contains(text, "not ready yet") {
		t.Errorf("the input went ahead of the snapshot: %s", text)
	}
	if text := input("\x03"); strings.Contains(text, "not ready yet") {
		t.Errorf("the command cannot be stopped: %s", text)
	}
}
