package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWorktreeAbortRemovesOnlyItsCleanCheckout(t *testing.T) {
	t.Parallel()
	repo, base := initTestRepo(t), t.TempDir()
	runRawGit(t, repo, "commit", "--allow-empty", "-m", "initial")
	before := runRawGit(t, repo, "worktree", "list", "--porcelain")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path, abort, err := NewWorktreePreparer(base)(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := abort(); err != nil {
		t.Fatal(err)
	}
	if after := runRawGit(t, repo, "worktree", "list", "--porcelain"); after != before {
		t.Errorf("Git registrations after abort: %q, want %q", after, before)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree holder after abort: %v", err)
	}
	if _, err := os.Stat(base); err != nil {
		t.Errorf("worktree base removed: %v", err)
	}
}

func TestWorktreeAbortPreservesUserFiles(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"checkout", "holder", "ignored"} {
		t.Run(location, func(t *testing.T) {
			t.Parallel()
			repo := initTestRepo(t)
			runRawGit(t, repo, "commit", "--allow-empty", "-m", "initial")
			path, abort, err := NewWorktreePreparer(t.TempDir())(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			dir := path
			if location == "holder" {
				dir = filepath.Dir(path)
			}
			file := filepath.Join(dir, "user-file")
			if location == "ignored" {
				writeFile(t, filepath.Join(repo, ".git", "info", "exclude"), "user-file\n")
			}
			writeFile(t, file, "preserve me")
			if err := abort(); err == nil {
				t.Error("abort did not report a nonempty directory")
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "preserve me" {
				t.Errorf("user file after abort: %q, %v", data, err)
			}
		})
	}
}

func TestWorktreeAbortPreservesNewCommits(t *testing.T) {
	t.Parallel()
	repo := initTestRepo(t)
	runRawGit(t, repo, "commit", "--allow-empty", "-m", "initial")
	path, abort, err := NewWorktreePreparer(t.TempDir())(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	runRawGit(t, path, "commit", "--allow-empty", "-m", "user change")
	head := runRawGit(t, path, "rev-parse", "HEAD")
	if err := abort(); err == nil {
		t.Error("abort did not report a moved HEAD")
	}
	if got := runRawGit(t, path, "rev-parse", "HEAD"); got != head {
		t.Errorf("retained HEAD = %q, want %q", got, head)
	}
}

func TestInterruptedCheckoutReleasesPrivateRegistration(t *testing.T) {
	t.Parallel()
	repo, base := initTestRepo(t), t.TempDir()
	writeFile(t, filepath.Join(repo, "tracked"), "in repo")
	runRawGit(t, repo, "add", "tracked")
	runRawGit(t, repo, "commit", "-m", "initial")
	before := runRawGit(t, repo, "worktree", "list", "--porcelain")
	holder, err := os.MkdirTemp(base, "webjjonku-wt-*")
	if err != nil {
		t.Fatal(err)
	}
	runRawGit(t, repo, "worktree", "add", "--detach", "--no-checkout", filepath.Join(holder, "worktree"), "HEAD")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := discardInterruptedCheckout(ctx, repo, holder); err != nil {
		t.Fatal(err)
	}
	if after := runRawGit(t, repo, "worktree", "list", "--porcelain"); after != before {
		t.Errorf("Git registrations after discard: %q, want %q", after, before)
	}
	if _, err := os.Stat(holder); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("holder after discard: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "tracked"))
	if err != nil || string(data) != "in repo" {
		t.Errorf("tracked file in source repo: %q, %v", data, err)
	}
}
