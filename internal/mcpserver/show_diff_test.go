package mcpserver

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/workspace"
)

func TestShowDiffCardIdentifiesTheRepositoryThatProducedThePatch(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend, frontend := filepath.Join(base, "backend"), filepath.Join(base, "frontend")
	for _, root := range []string{backend, frontend} {
		initGitRepoForChatTest(t, root, map[string]string{"README.md": "original\n"})
		if err := os.WriteFile(filepath.Join(root, "README.md"), []byte(filepath.Base(root)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rt, capture, cleanup := newLiveCapture(t, backend)
	defer rt.Close()
	defer cleanup()
	if _, err := rt.AttachMount(t.Context(), workspace.Mount{Root: frontend}); err != nil {
		t.Fatal(err)
	}
	const chat = "c_000000000097"
	capture.call(t, "set_project_root", map[string]any{"chat_id": chat, "path": frontend})
	for _, tc := range []struct{ workspace, path, repo, target string }{
		{"backend", "README.md", backend, filepath.Join(backend, "README.md")},
		{"", "README.md", frontend, filepath.Join(frontend, "README.md")},
		{"backend", "", backend, backend},
	} {
		res := capture.call(t, "show_diff", map[string]any{
			"chat_id": chat, "workspace": tc.workspace, "path": tc.path, "since": "git_head", "advance": false,
		})
		if patch := firstTextContent(t, res); !strings.Contains(patch, "+"+filepath.Base(tc.repo)) {
			t.Fatalf("wrong patch for %q: %s", tc.workspace, patch)
		}
		event := capture.last(t, "show_diff")
		if event.TargetPath != tc.target || event.Body == nil || event.Body.TitlePath != tc.target {
			t.Errorf("patch for %s was labeled %s, card %+v", tc.target, event.TargetPath, event.Body)
		}
	}
}

func TestShowDiffKeepsWhitespaceInNestedRepositoryName(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows folds trailing spaces in directory names")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api", "api "} {
		repo := filepath.Join(base, name)
		initGitRepoForChatTest(t, repo, map[string]string{"notes.txt": "old\n"})
		if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte(name+"-edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rt, capture, cleanup := newLiveCapture(t, base)
	defer rt.Close()
	defer cleanup()
	for _, path := range []string{"api /notes.txt", "api "} {
		res := capture.call(t, "show_diff", map[string]any{"path": path, "since": "git_head", "advance": false})
		if patch := firstTextContent(t, res); !strings.Contains(patch, "+api -edited") {
			t.Errorf("selected the wrong repository for %q: %s", path, patch)
		}
		ev := capture.last(t, "show_diff")
		want := filepath.Join(base, path)
		if ev.TargetPath != want || ev.Body == nil || ev.Body.TitlePath != want {
			t.Errorf("wrong live target for %q: %+v", path, ev)
		}
	}
}

func TestRejectedDiffDoesNotBorrowTheActiveChatPath(t *testing.T) {
	t.Parallel()
	rt, capture, cleanup := newLiveCapture(t, t.TempDir())
	defer rt.Close()
	defer cleanup()
	other, err := rt.AttachMount(t.Context(), workspace.Mount{Alias: "other", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"workspace": "other", "path": "README.md", "advance": "invalid"}
	result := callMCPTool(t, t.Context(), capture.cs, "show_diff", args)
	if !result.IsError {
		t.Fatalf("expected show_diff with invalid advance to fail, got %+v", result)
	}
	event := capture.last(t, "show_diff")
	want := filepath.Join(other.Root, "README.md")
	if event.Status != "error" || event.TargetPath != want {
		t.Errorf("rejected diff borrowed the active chat path: status = %q, target = %q, want %q", event.Status, event.TargetPath, want)
	}
	if event.Body != nil && event.Body.TitlePath != want {
		t.Errorf("rejected diff card title path = %q, want %q", event.Body.TitlePath, want)
	}
	result = callMCPTool(t, t.Context(), capture.cs, "show_diff", map[string]any{"workspace": "unknown", "path": "README.md"})
	if !result.IsError {
		t.Fatalf("expected show_diff with unknown workspace to fail, got %+v", result)
	}
	event = capture.last(t, "show_diff")
	if event.TargetPath != "" {
		t.Errorf("unknown workspace diff borrowed path %q, want empty target", event.TargetPath)
	}
}
