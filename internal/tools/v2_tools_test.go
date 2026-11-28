package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/workspace"
)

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
