package mcpserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
)

func limitWait(t *testing.T, limit time.Duration) {
	t.Helper()
	before := snapshotWait
	snapshotWait = limit
	t.Cleanup(func() { snapshotWait = before })
}

// The snapshot of the folder that a chat works in now says nothing about a command that
// runs in another one.
func TestARunningCommandCanBeReadAndStoppedDuringASnapshot(t *testing.T) {
	limitWait(t, 3*time.Second)
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const chat = "c_000000000075"
	started := firstTextContent(t, callMCPTool(t, t.Context(), cs, "exec_command", map[string]any{
		"chat_id": chat, "cmd": "sleep 30", "yield_time_ms": 250,
	}))
	var id int
	if _, after, ok := strings.Cut(started, "session_id="); !ok {
		t.Fatalf("no command runs: %s", started)
	} else if _, err := fmt.Sscan(after, &id); err != nil {
		t.Fatal(err)
	}
	callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": chat, "path": repo})
	git.started()
	for _, args := range []map[string]any{{"yield_time_ms": 250}, {"force_kill": true}} {
		args["chat_id"], args["session_id"] = chat, id
		begin := time.Now()
		res := callMCPTool(t, t.Context(), cs, "write_stdin", args)
		if text := firstTextContent(t, res); res.IsError || time.Since(begin) > 2*time.Second {
			t.Errorf("write_stdin %v after %v: %s", args, time.Since(begin).Round(time.Millisecond), text)
		}
	}
}

// A repository of which Git cannot take a snapshot, for example because of a file that it
// may not read, has no show_diff, but its files can change.
func TestASnapshotThatFailsLateStopsNoLaterChange(t *testing.T) {
	limitWait(t, 300*time.Millisecond)
	t.Setenv("FAILING_GIT", "always")
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	write := func(name string) string {
		return firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_file", map[string]any{
			"chat_id": "c_000000000076", "path": filepath.Join(repo, name), "content": "two\n",
		}))
	}
	if text := write("b.txt"); !strings.Contains(text, "not ready yet") {
		t.Errorf("a change went ahead of the first snapshot: %s", text)
	}
	git.finish()
	for deadline := time.Now().Add(time.Minute); strings.Contains(write("c.txt"), "not ready yet"); {
		if time.Now().After(deadline) {
			t.Fatal("no change is possible after Git failed")
		}
	}
	for _, name := range []string{"d.txt", "e.txt"} { // Git needs more than a second to fail again
		if text := write(name); strings.Contains(text, "not ready yet") {
			t.Errorf("%s: %s", name, text)
		}
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Error(err)
		}
	}
}

// Git can fail once, for example because another program holds a file. The next change
// waits for the new snapshot, or the diff would not show it.
func TestAChangeAfterAFailedSnapshotIsInTheDiff(t *testing.T) {
	limitWait(t, 20*time.Second)
	t.Setenv("FAILING_GIT", "once")
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	git.finish()
	const chat = "c_000000000077"
	for _, name := range []string{"b.txt", "c.txt"} {
		res := callMCPTool(t, t.Context(), cs, "write_file", map[string]any{"chat_id": chat, "path": filepath.Join(repo, name), "content": "two\n"})
		if res.IsError {
			t.Fatalf("%s: %s", name, firstTextContent(t, res))
		}
	}
	diff := callMCPTool(t, t.Context(), cs, "show_diff", map[string]any{"chat_id": chat, "since": "project_open", "workspace": filepath.Base(repo)})
	if text := firstTextContent(t, diff); !strings.Contains(text, "c.txt") {
		t.Fatalf("the change is not in the diff: %s", text)
	}
}

// After the first snapshot, a change waits for nothing: a slow show_diff of another chat
// has its base already.
func TestAChangeDoesNotWaitForADiff(t *testing.T) {
	limitWait(t, 20*time.Second)
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const chat = "c_000000000078"
	write := func(name string) string {
		return firstTextContent(t, callMCPTool(t, t.Context(), cs, "write_file", map[string]any{
			"chat_id": chat, "path": filepath.Join(repo, name), "content": "two\n",
		}))
	}
	diff := map[string]any{"chat_id": chat, "since": "project_open", "workspace": filepath.Base(repo)}
	git.finish()
	write("b.txt")

	snapshotWait = 300 * time.Millisecond
	git.again()
	shown := make(chan string, 1)
	go func() { shown <- firstTextContent(t, callMCPTool(t, t.Context(), cs, "show_diff", diff)) }()
	git.started()
	if text := write("c.txt"); strings.Contains(text, "not ready yet") {
		t.Errorf("a change waited for a diff: %s", text)
	}
	if text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "show_diff", diff)); !strings.Contains(text, "not ready yet") || strings.Contains(text, "first") {
		t.Errorf("a second diff says: %s", text)
	}
	git.finish()
	if text := <-shown; !strings.Contains(text, "b.txt") {
		t.Errorf("the change is not in the diff: %s", text)
	}
}

// Git reads the whole work tree from each folder in it. A change through another folder of
// the tree would get into a snapshot that still runs, and the diff would not show it.
func TestAChangeWaitsForEachSnapshotThatCoversIt(t *testing.T) {
	const chat = "c_000000000079"
	write := func(folder string) map[string]any {
		return map[string]any{"path": filepath.Join(folder, "new.txt"), "content": "two\n"}
	}
	for name, tc := range map[string]struct {
		open    []string // the main folder is the first one, and only its snapshot is slow
		tool    string
		args    func(base string) map[string]any
		changed string
		waits   bool
	}{
		"a module in the main folder": {[]string{"repo"}, "lsp", func(base string) map[string]any {
			return map[string]any{"action": "rename", "path": filepath.Join(base, "repo", "api", "main.go"), "line": 3, "symbol": "start", "new_name": "begin", "apply": true}
		}, "api/main.go", true},
		"an open folder in the main folder": {[]string{"repo", "repo/web"}, "write_file", func(base string) map[string]any {
			return write(filepath.Join(base, "repo", "web"))
		}, "web/new.txt", true},
		"an open folder beside the main folder": {[]string{"repo/api", "repo/web"}, "write_file", func(base string) map[string]any {
			return write(filepath.Join(base, "repo", "web"))
		}, "web/new.txt", true},
		"an open folder that holds the main folder": {[]string{"repo/web", "repo"}, "write_file", func(base string) map[string]any {
			return write(filepath.Join(base, "repo"))
		}, "new.txt", true},
		"a repository in the main folder": {[]string{"repo", "repo/vendor"}, "git_commit", func(base string) map[string]any {
			return map[string]any{"workdir": filepath.Join(base, "repo", "vendor"), "message": "two", "stage_all": true}
		}, "vendor", true},
		"a folder without a repository that holds the main folder": {[]string{"repo", "."}, "exec_command", func(string) map[string]any {
			return map[string]any{"cmd": "echo two > repo/new.txt"}
		}, "new.txt", true},
		"another repository": {[]string{"repo", "other"}, "write_file", func(base string) map[string]any {
			return write(filepath.Join(base, "other"))
		}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			limit := time.Second
			if !tc.waits {
				limit = 20 * time.Second // for the own snapshot, which is not slow
			}
			limitWait(t, limit)
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			initGitRepoForChatTest(t, filepath.Join(base, "other"), map[string]string{"a.txt": "one\n"})
			repo := filepath.Join(base, "repo")
			initGitRepoForChatTest(t, filepath.Join(repo, "vendor"), map[string]string{"a.txt": "one\n"})
			initGitRepoForChatTest(t, repo, map[string]string{
				"api/go.mod": "module api\n", "api/main.go": "package main\n\nfunc start() {}\n\nfunc main() { start() }\n", "web/a.txt": "one\n",
			})
			cfg := config.Default()
			cfg.AllowWrite, cfg.AllowShell = true, true
			for _, folder := range tc.open {
				cfg.Roots = append(cfg.Roots, filepath.Join(base, filepath.FromSlash(folder)))
			}
			t.Setenv("SLOW_GIT_IN", cfg.Roots[0])
			git := slowGit(t)
			rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			git.started()
			cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
			defer cleanup()
			args := tc.args(base)
			args["chat_id"] = chat
			if len(tc.open) > 1 {
				callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": chat, "path": cfg.Roots[1]})
			}
			if tc.tool == "git_commit" {
				if err := os.WriteFile(filepath.Join(repo, "vendor", "new.txt"), []byte("two\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			call := func() string { return firstTextContent(t, callMCPTool(t, t.Context(), cs, tc.tool, args)) }

			if text := call(); strings.Contains(text, "not ready yet") != tc.waits {
				t.Errorf("the change got the answer: %s", text)
			}
			if !tc.waits {
				return
			}
			if tc.tool == "lsp" {
				if _, err := exec.LookPath("gopls"); err != nil {
					return
				}
			}
			git.finish()
			snapshotWait = time.Minute
			answer := call()
			diff := callMCPTool(t, t.Context(), cs, "show_diff", map[string]any{"chat_id": chat, "since": "project_open", "workspace": cfg.Roots[0]})
			if text := firstTextContent(t, diff); !strings.Contains(text, tc.changed+" ") {
				t.Errorf("the change (%s) is not in the diff: %s", answer, text)
			}
		})
	}
}

// A module is a part of its project, which has the snapshot. One more for each module would
// read the whole repository again, and all other changes would wait for it.
func TestARenameInAModuleNeedsNoSnapshotOfItsOwn(t *testing.T) {
	limitWait(t, 20*time.Second)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	initGitRepoForChatTest(t, repo, map[string]string{"api/go.mod": "module api\n", "api/main.go": "package main\n\nfunc main() {}\n"})
	git := slowGit(t)
	cfg := config.Default()
	cfg.Roots, cfg.AllowWrite = []string{repo}, true
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const chat = "c_000000000082"
	git.started()
	git.finish()
	callMCPTool(t, t.Context(), cs, "write_file", map[string]any{"chat_id": chat, "path": "a.txt", "content": "one\n"})

	snapshotWait = time.Second
	git.again()
	text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "lsp", map[string]any{
		"chat_id": chat, "action": "rename", "path": "api/main.go", "line": 3, "symbol": "missing", "new_name": "other", "apply": true,
	}))
	if strings.Contains(text, "not ready yet") {
		t.Errorf("the rename waited for a second snapshot: %s", text)
	}
}

func TestEveryChangeGivesUpBeforeTheConnectionEnds(t *testing.T) {
	limitWait(t, 300*time.Millisecond)
	rt, repo, git := largeSecondFolder(t)
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const chat = "c_000000000074"
	file := filepath.Join(repo, "a.txt")
	read := firstTextContent(t, callMCPTool(t, t.Context(), cs, "read_file", map[string]any{"chat_id": chat, "path": file}))
	header, _, _ := strings.Cut(read, "\n") // [a.txt#tag]
	header = strings.Replace(header, "a.txt", file, 1)

	calls := map[string]map[string]any{
		"write_file":   {"path": filepath.Join(repo, "b.txt"), "content": "two\n"},
		"edit":         {"input": header + "\nPUT 1:\n+two\n"},
		"exec_command": {"workdir": repo, "cmd": "echo two > b.txt"},
		"git_commit":   {"workdir": repo, "message": "two", "stage_all": true},
		"lsp":          {"action": "rename", "path": file, "line": 1, "symbol": "one", "new_name": "two", "apply": true},
	}
	call := func(name string) string {
		args := calls[name]
		args["chat_id"] = chat
		res := callMCPTool(t, t.Context(), cs, name, args)
		text := firstTextContent(t, res)
		if strings.Contains(text, "not ready yet") && !res.IsError {
			t.Errorf("%s reports a success: %s", name, text)
		}
		return text
	}
	for name := range calls {
		if text := call(name); !strings.Contains(text, "not ready yet") {
			t.Errorf("%s did not give up: %s", name, text)
		}
	}
	unchanged(t, repo)
	if found := rt.Failures().Recent(10); len(found) != 0 {
		t.Errorf("a wait is recorded as a problem of the program: %+v", found)
	}

	// The snapshot continues after the calls gave up, and the next call finds it.
	git.finish()
	snapshotWait = 20 * time.Second
	for _, name := range []string{"write_file", "edit"} {
		if text := call(name); strings.Contains(text, "not ready yet") {
			t.Errorf("%s: %s", name, text)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); err != nil {
		t.Error(err)
	}
	diff := callMCPTool(t, t.Context(), cs, "show_diff", map[string]any{"chat_id": chat, "since": "project_open", "workspace": filepath.Base(repo)})
	if text := firstTextContent(t, diff); !strings.Contains(text, "b.txt") || !strings.Contains(text, "a.txt") {
		t.Errorf("the changes are not in the diff: %s", text)
	}
}
