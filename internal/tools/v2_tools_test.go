package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/workspace"
)

func TestListProjectsEnrichesOnlyVisiblePrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git tracing requires a POSIX shell")
	}
	h := newTestHarness(t, true)
	for _, name := range []string{"zulu", "alpha", "middle"} {
		dir := filepath.Join(h.repo, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# "+name+" description\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.ws.AttachMount(workspace.Mount{Root: filepath.Join(h.repo, "zulu")}); err != nil {
		t.Fatal(err)
	}

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	trace := filepath.Join(bin, "directories")
	const wrapper = `#!/bin/sh
pwd -P >> "$PROJECTS_TRACE"
exec "$PROJECTS_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROJECTS_GIT", git)
	t.Setenv("PROJECTS_TRACE", trace)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out := h.call("list_projects", map[string]any{"query": " \t\n ", "limit": 2})
	if out.IsError || !strings.Contains(out.Text, "2 shown of 4") || !strings.Contains(out.Text, "2 more omitted") ||
		!strings.Contains(out.Text, "[branch: main]: alpha description") || strings.Contains(out.Text, "middle description") {
		t.Fatalf("unexpected visible projects: %s", out.Text)
	}
	calls, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if want := h.repo + "\n" + filepath.Join(h.repo, "alpha") + "\n"; string(calls) != want {
		t.Fatalf("git ran in %q, want only the visible projects %q", calls, want)
	}
}

func TestListProjectsFiltersBranchesBeyondLimit(t *testing.T) {
	h := newTestHarness(t, true)
	for _, name := range []string{"first", "second"} {
		cmd := exec.Command("git", "init", "-b", "late-branch-match", filepath.Join(h.repo, name))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, output)
		}
	}
	out := h.call("list_projects", map[string]any{"query": " LATE-BRANCH-MATCH ", "limit": 1})
	if out.IsError || !strings.Contains(out.Text, "1 shown of 2") ||
		!strings.Contains(out.Text, filepath.Join(h.repo, "first")+" [branch: late-branch-match]") ||
		strings.Contains(out.Text, filepath.Join(h.repo, "second")) {
		t.Fatalf("unexpected branch matches: %s", out.Text)
	}
}

func TestGitCommitAllowedEmailsAndMultiMountWorkspace(t *testing.T) {
	h := newTestHarness(t, true)

	// Attach a second workspace mount with a work git identity and isolated env.
	workRepo := filepath.Join(h.base, "work-repo")
	if err := os.MkdirAll(workRepo, 0o755); err != nil {
		t.Fatalf("mkdir workRepo: %v", err)
	}
	initTestGitRepo(t, workRepo)
	if err := os.WriteFile(filepath.Join(workRepo, "work.txt"), []byte("hello work\n"), 0o644); err != nil {
		t.Fatalf("write work.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.repo, "personal.txt"), []byte("hello personal\n"), 0o644); err != nil {
		t.Fatalf("write personal.txt: %v", err)
	}

	workEnv := append([]string{}, os.Environ()...)
	workEnv = append(workEnv,
		"GIT_AUTHOR_NAME=Work Dev",
		"GIT_AUTHOR_EMAIL=alice@company.com",
		"GIT_COMMITTER_NAME=Work Dev",
		"GIT_COMMITTER_EMAIL=alice@company.com",
		"MOUNT_MARKER=work-mount-env",
	)
	if _, err := h.ws.AttachMount(workspace.Mount{
		Alias:    "work-repo",
		Root:     workRepo,
		Env:      workEnv,
		GitName:  "Work Dev",
		GitEmail: "alice@company.com",
	}); err != nil {
		t.Fatalf("AttachMount: %v", err)
	}

	// Restrict commits to alice@company.com only.
	h.cfg.Git.AllowedGitEmails = []string{"alice@company.com"}

	// Commit in personal repo (test@example.com) must be blocked by allowedGitEmails.
	blocked := h.call("git_commit", map[string]any{
		"message":   "should fail",
		"stage_all": true,
	})
	if !blocked.IsError || !strings.Contains(blocked.Text, "allowedGitEmails") {
		t.Fatalf("expected allowedGitEmails rejection, got isErr=%v text=%s", blocked.IsError, blocked.Text)
	}

	// Commit in work-repo via explicit workspace parameter succeeds with alice@company.com.
	allowed := h.call("git_commit", map[string]any{
		"workspace": "work-repo",
		"message":   "work commit",
		"stage_all": true,
	})
	if allowed.IsError {
		t.Fatalf("expected work-repo commit to succeed, got: %s", allowed.Text)
	}

	// exec_command targeting workspace=work-repo inherits work-repo's captured env.
	cmd := "printf '%s' \"$MOUNT_MARKER\""
	if runtime.GOOS == "windows" {
		cmd = "echo %MOUNT_MARKER%"
	}
	execOut := h.call("exec_command", map[string]any{
		"workspace": "work-repo",
		"cmd":       cmd,
	})
	if execOut.IsError || !strings.Contains(execOut.Text, "work-mount-env") {
		t.Fatalf("expected work-mount-env from exec_command, got isErr=%v text=%s", execOut.IsError, execOut.Text)
	}

	// list_projects displays attached alias and git email metadata.
	listOut := h.call("list_projects", nil)
	if listOut.IsError || !strings.Contains(listOut.Text, "work-repo") || !strings.Contains(listOut.Text, "alice@company.com") {
		t.Fatalf("list_projects missing mount metadata: %s", listOut.Text)
	}
}
