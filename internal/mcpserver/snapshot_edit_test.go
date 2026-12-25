package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
)

const manyLines = "line one\nline two\nline three\nline four\nline five\nline six\n"

// editable returns the header of an edit for a file, as a chat gets it from read_file.
func editable(t *testing.T, cs *mcp.ClientSession, chat, path string) string {
	t.Helper()
	text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "read_file", map[string]any{"chat_id": chat, "path": path}))
	_, rest, _ := strings.Cut(text, "#")
	tag, _, ok := strings.Cut(rest, "]")
	if !ok {
		t.Fatalf("no tag in %s", text)
	}
	return "[" + path + "#" + tag + "]\n"
}

// One edit can change two folders, and only the second one waits. The edit starts again
// after the wait, so it must not have written anything into the first one.
func TestAnEditOfTwoFoldersIsDoneOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		insert, from, to string // the person changes from into to during the wait
	}{
		"nobody else writes":            {"PUT >1:", "", ""},
		"a person changes another line": {"PUT >1:", "line six", "line six of the person"},
		"an insertion at the end":       {"PUT >$:", "line one", "line one of the person"},
	} {
		t.Run(name, func(t *testing.T) {
			limitWait(t, 20*time.Second)
			rt, repo, git := largeSecondFolder(t)
			first, second := filepath.Join(rt.Workspace().ActiveRoot(), "x.txt"), filepath.Join(repo, "a.txt")
			if err := os.WriteFile(first, []byte(manyLines), 0o600); err != nil {
				t.Fatal(err)
			}
			cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
			defer cleanup()
			input := editable(t, cs, waitingChat, first) + tc.insert + "\n+INSERTED\n" + editable(t, cs, waitingChat, second) + "PUT 1:\n+two\n"
			answer := make(chan *mcp.CallToolResult, 1)
			go func() {
				answer <- callMCPTool(t, t.Context(), cs, "edit", map[string]any{"chat_id": waitingChat, "input": input})
			}()
			git.started()
			time.Sleep(300 * time.Millisecond)
			during := content(t, first)
			if during != manyLines {
				t.Errorf("the edit wrote before the snapshot of the other folder: %q", during)
			}
			if err := os.WriteFile(first, []byte(strings.Replace(during, tc.from, tc.to, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			git.finish()
			res := <-answer
			inserted, changed := strings.Count(content(t, first), "INSERTED"), content(t, second) == "two\n"
			if done := !res.IsError; done && (inserted != 1 || !changed) || !done && (inserted != 0 || changed) {
				t.Errorf("error %v, %d insertions, second file changed: %v\n%s", res.IsError, inserted, changed, firstTextContent(t, res))
			}
			if !strings.Contains(content(t, first), tc.to) {
				t.Error("the change of the person is lost")
			}
		})
	}
}

func content(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// An edit that waits for a large folder is no reason for other chats to wait.
func TestAnEditThatWaitsBlocksNoOtherEdit(t *testing.T) {
	limitWait(t, 20*time.Second)
	rt, repo, git := largeSecondFolder(t)
	small := filepath.Join(rt.Workspace().ActiveRoot(), "x.txt")
	if err := os.WriteFile(small, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	const other = "c_000000000091"
	large, input := editable(t, cs, waitingChat, filepath.Join(repo, "a.txt")), editable(t, cs, other, small)
	waits := make(chan *mcp.CallToolResult, 1)
	go func() {
		waits <- callMCPTool(t, t.Context(), cs, "edit", map[string]any{"chat_id": waitingChat, "input": large + "PUT 1:\n+two\n"})
	}()
	git.started()
	time.Sleep(300 * time.Millisecond)
	edited := make(chan *mcp.CallToolResult, 1)
	go func() {
		edited <- callMCPTool(t, t.Context(), cs, "edit", map[string]any{"chat_id": other, "input": input + "PUT 1:\n+two\n"})
	}()
	select {
	case res := <-edited:
		if res.IsError || content(t, small) != "two\n" {
			t.Errorf("%s", firstTextContent(t, res))
		}
	case <-time.After(8 * time.Second):
		t.Error("an edit in a small folder waits for the snapshot of a large one")
	}
	git.finish()
	if res := <-waits; res.IsError || content(t, filepath.Join(repo, "a.txt")) != "two\n" {
		t.Errorf("%s", firstTextContent(t, res))
	}
}

// An edit that changes nothing needs no snapshot, and a chat hears its mistake at once.
func TestAnEditThatChangesNothingDoesNotWait(t *testing.T) {
	limitWait(t, 3*time.Second)
	rt, repo, git := largeSecondFolder(t, func(cfg *config.Config) { cfg.AllowShell = false })
	defer git.finish()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	a := filepath.Join(repo, "a.txt")
	input := editable(t, cs, waitingChat, a)
	for name, c := range map[string]struct{ input, want string }{
		"no such file":      {"[" + filepath.Join(repo, "missing.txt") + "#ABCD]\nPUT 1:\n+two\n", "missing.txt"},
		"an old tag":        {"[" + a + "#0000]\nPUT 1:\n+two\n", "tag mismatch"},
		"the same content":  {input + "PUT 1:\n+one\n", "No changes applied"},
		"a protected file":  {"[" + filepath.Join(repo, ".git", "hooks", "new") + "#NEW]\nPUT <1:\n+two\n", "denied"},
		"a second mistake":  {input + "PUT 1:\n+two\n[" + filepath.Join(repo, "b.txt") + "#ABCD]\nPUT 1:\n+two\n", "b.txt"},
		"an unknown folder": {"[" + filepath.Join(t.TempDir(), "x.txt") + "#ABCD]\nPUT 1:\n+two\n", "outside"},
	} {
		text := firstTextContent(t, callMCPTool(t, t.Context(), cs, "edit", map[string]any{"chat_id": waitingChat, "input": c.input}))
		if !strings.Contains(text, c.want) || strings.Contains(text, "nothing was changed") {
			t.Errorf("%s: want %q, got %s", name, c.want, text)
		}
	}
	unchanged(t, repo)
}
