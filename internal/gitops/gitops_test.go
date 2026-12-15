package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/workspace"
)

var _ workspace.WorktreeCreator = DetachedWorktreeCreator

// runRawGit executes git directly for independent test fixture setup and oracle checks.
func runRawGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("raw git %v in %s failed: %v\noutput:\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runRawGit(t, dir, "init", "-b", "main")
	runRawGit(t, dir, "config", "user.name", "Test User")
	runRawGit(t, dir, "config", "user.email", "test@example.com")
	runRawGit(t, dir, "config", "commit.gpgsign", "false")
	runRawGit(t, dir, "config", "gc.auto", "0")
	runRawGit(t, dir, "config", "maintenance.auto", "false")
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func snapshotDirTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return files
}

func assertDirTreesEqual(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s file count mutated: before=%d (%v) after=%d (%v)", label, len(before), mapKeys(before), len(after), mapKeys(after))
	}
	for k, bv := range before {
		av, ok := after[k]
		if !ok {
			t.Fatalf("%s file %q disappeared", label, k)
		}
		if !bytes.Equal(bv, av) {
			t.Fatalf("%s file %q bytes mutated", label, k)
		}
	}
}

func mapKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestSafeGitArgsAndImmutability(t *testing.T) {
	t.Parallel()
	// Property: SafeGitArgs always includes all 4 safety -c overrides and returns a fresh slice.
	// Fault detected: Missing safety flag or shared mutable backing array.
	want := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + platform.NullDevice(),
		"-c", "diff.external=",
		"-c", "core.pager=cat",
	}
	got := SafeGitArgs()
	if !slices.Equal(got, want) {
		t.Fatalf("SafeGitArgs() = %v, want %v", got, want)
	}
	got[1] = "mutated=true"
	got2 := SafeGitArgs()
	if !slices.Equal(got2, want) {
		t.Fatalf("SafeGitArgs() backing array was mutated: %v", got2)
	}
}

func TestStripWindowsVerbatimPrefix(t *testing.T) {
	t.Parallel()
	// Property: Strips \\?\UNC\ -> \\ and \\?\ -> "", leaving ordinary paths intact.
	// Fault detected: Broken UNC conversion, case sensitivity failure, or mangled non-verbatim paths.
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "drive_verbatim", in: `\\?\C:\Users\dev\repo`, want: `C:\Users\dev\repo`},
		{name: "unc_verbatim_upper", in: `\\?\UNC\server\share\repo`, want: `\\server\share\repo`},
		{name: "unc_verbatim_lower", in: `\\?\unc\server\share\repo`, want: `\\server\share\repo`},
		{name: "plain_unc", in: `\\server\share\repo`, want: `\\server\share\repo`},
		{name: "plain_windows", in: `C:\Users\dev\repo`, want: `C:\Users\dev\repo`},
		{name: "unix_abs", in: `/home/dev/repo`, want: `/home/dev/repo`},
		{name: "relative", in: `sub/dir`, want: `sub/dir`},
		{name: "empty", in: ``, want: ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := StripWindowsVerbatimPrefix(tc.in); got != tc.want {
				t.Fatalf("StripWindowsVerbatimPrefix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSafeGitBlocksHooksAndExternalDiff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook fixture")
	}
	t.Parallel()
	// Property: SAFE_GIT_ARGS prevents .git/hooks/* and diff.external scripts from ever executing.
	// Fault detected: Omitting core.hooksPath or diff.external= allows arbitrary code execution via repo hooks.
	repo := initTestRepo(t)
	writeFile(t, filepath.Join(repo, "a.txt"), "initial\n")
	runRawGit(t, repo, "add", "a.txt")
	runRawGit(t, repo, "commit", "-m", "initial")

	sentinel := filepath.Join(t.TempDir(), "hook_triggered")
	hookScript := fmt.Sprintf("#!/bin/sh\necho pwned > %q\nexit 1\n", sentinel)
	for _, hookName := range []string{"pre-commit", "commit-msg", "post-commit", "pre-push"} {
		hp := filepath.Join(repo, ".git", "hooks", hookName)
		writeFile(t, hp, hookScript)
		if err := os.Chmod(hp, 0o755); err != nil {
			t.Fatalf("chmod hook %s: %v", hookName, err)
		}
	}

	extDiffScript := filepath.Join(t.TempDir(), "extdiff.sh")
	writeFile(t, extDiffScript, fmt.Sprintf("#!/bin/sh\necho extdiff > %q\n", sentinel))
	if err := os.Chmod(extDiffScript, 0o755); err != nil {
		t.Fatalf("chmod extdiff: %v", err)
	}
	runRawGit(t, repo, "config", "diff.external", extDiffScript)

	ctx := context.Background()
	writeFile(t, filepath.Join(repo, "a.txt"), "modified\n")

	if _, err := Status(ctx, repo, ""); err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if _, err := DiffStat(ctx, repo); err != nil {
		t.Fatalf("DiffStat failed: %v", err)
	}

	cm := NewCheckpointManager(nil)
	defer func() { _ = cm.Close() }()
	if _, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{Since: SinceGitHead}); err != nil {
		t.Fatalf("ShowDiff failed: %v", err)
	}

	if _, err := Commit(ctx, repo, CommitRequest{
		Message: "commit without hook execution",
		Paths:   []string{"a.txt"},
	}); err != nil {
		t.Fatalf("Commit failed (hook may have run): %v", err)
	}

	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious hook or diff.external executed; sentinel %s exists", sentinel)
	}
}

func checkStatusFilters(t *testing.T, repo string) {
	t.Helper()
	ctx := context.Background()
	stAll, err := Status(ctx, repo, "")
	if err != nil {
		t.Fatalf("Status unfiltered: %v", err)
	}
	if !strings.Contains(stAll, "README.md") || !strings.Contains(stAll, "-weird.txt") {
		t.Fatalf("unexpected unfiltered status:\n%s", stAll)
	}
	stWeird, err := Status(ctx, repo, "-weird.txt")
	if err != nil {
		t.Fatalf("Status on flag-like file: %v", err)
	}
	if !strings.Contains(stWeird, "-weird.txt") || strings.Contains(stWeird, "README.md") {
		t.Fatalf("filtered status did not isolate -weird.txt:\n%s", stWeird)
	}
}

func checkPathEscapes(t *testing.T, repo string) {
	t.Helper()
	ctx := context.Background()
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	writeFile(t, outsideFile, "secret\n")
	for _, badPath := range []string{"../outside", "sub/../../outside", outsideFile, "bad\x00name"} {
		if _, err := Status(ctx, repo, badPath); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Status(%q) err = %v, want ErrInvalidPath", badPath, err)
		}
		if _, err := Log(ctx, repo, 5, true, badPath); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Log(%q) err = %v, want ErrInvalidPath", badPath, err)
		}
	}
}

func checkCommitGuards(t *testing.T, repo string) {
	t.Helper()
	ctx := context.Background()
	if _, err := Commit(ctx, repo, CommitRequest{Message: "   ", StageAll: true}); !errors.Is(err, ErrEmptyCommitMessage) {
		t.Fatalf("Commit empty msg err = %v, want ErrEmptyCommitMessage", err)
	}
	if _, err := Commit(ctx, repo, CommitRequest{Message: "should fail", Paths: []string{"README.md", "../outside"}}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Commit escape path err = %v, want ErrInvalidPath", err)
	}
	staged := runRawGit(t, repo, "diff", "--cached", "--name-only")
	if staged != "" {
		t.Fatalf("failed Commit leaked staged files into index: %q", staged)
	}
}

func checkCommitFlagLike(t *testing.T, repo string) {
	t.Helper()
	ctx := context.Background()
	if _, err := Commit(ctx, repo, CommitRequest{Message: "- add flag-like file", Paths: []string{"-weird.txt"}}); err != nil {
		t.Fatalf("Commit -weird.txt failed: %v", err)
	}
	committedFiles := runRawGit(t, repo, "show", "--name-only", "--pretty=format:", "HEAD")
	if strings.TrimSpace(committedFiles) != "-weird.txt" {
		t.Fatalf("committed files = %q, want -weird.txt", committedFiles)
	}
	headMsg := runRawGit(t, repo, "log", "-1", "--pretty=format:%s")
	if headMsg != "- add flag-like file" {
		t.Fatalf("HEAD message = %q, want %q", headMsg, "- add flag-like file")
	}
}

func checkLogCounts(t *testing.T, repo string) {
	t.Helper()
	ctx := context.Background()
	logDefault, err := Log(ctx, repo, 0, true, "")
	if err != nil {
		t.Fatalf("Log default count: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(logDefault), "\n"); len(lines) != 10 {
		t.Fatalf("Log(count=0) returned %d lines, want 10", len(lines))
	}
	logMax, err := Log(ctx, repo, 200, true, "")
	if err != nil {
		t.Fatalf("Log max clamp: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(logMax), "\n"); len(lines) != 50 {
		t.Fatalf("Log(count=200) returned %d lines, want 50", len(lines))
	}
	logWeird, err := Log(ctx, repo, 10, true, "-weird.txt")
	if err != nil {
		t.Fatalf("Log(-weird.txt): %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(logWeird), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "- add flag-like file") {
		t.Fatalf("Log(-weird.txt) unexpected:\n%s", logWeird)
	}
	logFull, err := Log(ctx, repo, 1, false, "")
	if err != nil {
		t.Fatalf("Log(oneline=false): %v", err)
	}
	if !strings.Contains(logFull, "Author:") || !strings.Contains(logFull, "commit ") {
		t.Fatalf("Log(oneline=false) missing full format:\n%s", logFull)
	}
}

func TestStatusLogCommitAndPathSafety(t *testing.T) {
	t.Parallel()
	// Property: Status/Log/Commit honor path filters, count bounds [1,50], flag-like filenames,
	// and reject path escapes before mutating index state.
	// Fault detected: Missing "--" before pathspecs, unbounded log count, or partial staging on rejected path.
	repo := initTestRepo(t)
	ctx := context.Background()

	writeFile(t, filepath.Join(repo, "README.md"), "hello\n")
	writeFile(t, filepath.Join(repo, "-weird.txt"), "flag-like filename\n")
	writeFile(t, filepath.Join(repo, "sub", "nested.txt"), "nested\n")

	checkStatusFilters(t, repo)
	checkPathEscapes(t, repo)
	checkCommitGuards(t, repo)
	checkCommitFlagLike(t, repo)
	if _, err := Commit(ctx, repo, CommitRequest{Message: "stage all", StageAll: true}); err != nil {
		t.Fatalf("Commit StageAll failed: %v", err)
	}
	for i := range 55 {
		writeFile(t, filepath.Join(repo, "counter.txt"), fmt.Sprintf("n=%d\n", i))
		runRawGit(t, repo, "add", "counter.txt")
		runRawGit(t, repo, "commit", "-m", fmt.Sprintf("commit-%02d", i))
	}
	checkLogCounts(t, repo)
}

type checkpointFixture struct {
	repo          string
	cm            *CheckpointManager
	store         *artifact.Store
	indexBefore   []byte
	objectsBefore map[string][]byte
}

func setupCheckpointFixture(t *testing.T) checkpointFixture {
	t.Helper()
	ctx := context.Background()
	repo := initTestRepo(t)
	writeFile(t, filepath.Join(repo, "tracked.txt"), "line1\nline2\n")
	runRawGit(t, repo, "add", "tracked.txt")
	runRawGit(t, repo, "commit", "-m", "base")
	writeFile(t, filepath.Join(repo, "pre_dirty.txt"), "user dirty file\n")
	indexBefore, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index: %v", err)
	}
	objectsBefore := snapshotDirTree(t, filepath.Join(repo, ".git", "objects"))
	store := artifact.NewStore(t.TempDir())
	cm := NewCheckpointManager(store)
	if err := cm.EnsureProjectOpen(ctx, repo); err != nil {
		t.Fatalf("EnsureProjectOpen: %v", err)
	}
	writeFile(t, filepath.Join(repo, "tracked.txt"), "line1\nline2-edited\n")
	writeFile(t, filepath.Join(repo, "untracked_new.txt"), "brand new untracked\n")
	return checkpointFixture{repo: repo, cm: cm, store: store, indexBefore: indexBefore, objectsBefore: objectsBefore}
}

func checkLastDiffAdvance(t *testing.T, f checkpointFixture) {
	t.Helper()
	ctx := context.Background()
	d1, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceLastDiff, Advance: new(false)})
	if err != nil {
		t.Fatalf("ShowDiff d1: %v", err)
	}
	if !d1.HasChanges || d1.Advanced {
		t.Fatalf("d1 HasChanges=%v Advanced=%v, want true/false", d1.HasChanges, d1.Advanced)
	}
	if !strings.Contains(d1.Text, "line2-edited") || !strings.Contains(d1.Text, "brand new untracked") {
		t.Fatalf("d1 missing tracked or untracked changes:\n%s", d1.Text)
	}
	if strings.Contains(d1.Text, "pre_dirty.txt") {
		t.Fatalf("d1 should not include pre-existing dirty file from before project_open:\n%s", d1.Text)
	}
	d2, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceLastDiff, Advance: new(true)})
	if err != nil {
		t.Fatalf("ShowDiff d2: %v", err)
	}
	if !d2.HasChanges || !d2.Advanced || !strings.Contains(d2.Text, "brand new untracked") {
		t.Fatalf("d2 unexpected: HasChanges=%v Advanced=%v text:\n%s", d2.HasChanges, d2.Advanced, d2.Text)
	}
	d3, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceLastDiff})
	if err != nil {
		t.Fatalf("ShowDiff d3: %v", err)
	}
	if d3.HasChanges {
		t.Fatalf("d3 expected no changes after advance, got:\n%s", d3.Text)
	}
}

func checkOpenHeadDiffs(t *testing.T, f checkpointFixture) {
	t.Helper()
	ctx := context.Background()
	dOpen, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceProjectOpen, Advance: new(false)})
	if err != nil {
		t.Fatalf("ShowDiff project_open: %v", err)
	}
	if !dOpen.HasChanges || !strings.Contains(dOpen.Text, "untracked_new.txt") || strings.Contains(dOpen.Text, "pre_dirty.txt") {
		t.Fatalf("project_open diff mismatch:\n%s", dOpen.Text)
	}
	dHead, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceGitHead, Advance: new(false)})
	if err != nil {
		t.Fatalf("ShowDiff git_head: %v", err)
	}
	if !strings.Contains(dHead.Text, "pre_dirty.txt") || !strings.Contains(dHead.Text, "untracked_new.txt") {
		t.Fatalf("git_head diff missing expected files:\n%s", dHead.Text)
	}
}

func checkStatPathDiffs(t *testing.T, f checkpointFixture) {
	t.Helper()
	ctx := context.Background()
	dStatOnly, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceGitHead, Advance: new(false), IncludePatch: new(false)})
	if err != nil {
		t.Fatalf("ShowDiff stat only: %v", err)
	}
	if dStatOnly.Patch != "" || strings.Contains(dStatOnly.Text, "@@ ") || !strings.Contains(dStatOnly.Text, "tracked.txt") {
		t.Fatalf("IncludePatch=false unexpected output:\n%s", dStatOnly.Text)
	}
	dFiltered, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceGitHead, Advance: new(false), Path: "tracked.txt"})
	if err != nil {
		t.Fatalf("ShowDiff filtered: %v", err)
	}
	if !strings.Contains(dFiltered.Text, "line2-edited") || strings.Contains(dFiltered.Text, "untracked_new.txt") {
		t.Fatalf("path filter did not isolate tracked.txt:\n%s", dFiltered.Text)
	}
	if _, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Path: "../escape"}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("ShowDiff escape err = %v, want ErrInvalidPath", err)
	}
}

func checkDiffSpill(t *testing.T, f checkpointFixture) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: "invalid_mode"}); !errors.Is(err, ErrInvalidSince) {
		t.Fatalf("ShowDiff invalid since err = %v, want ErrInvalidSince", err)
	}
	var big strings.Builder
	for i := range 350 {
		fmt.Fprintf(&big, "oversized-line-%04d: %s\n", i, strings.Repeat("x", 60))
	}
	writeFile(t, filepath.Join(f.repo, "big.txt"), big.String())
	dBig, err := f.cm.ShowDiff(ctx, f.repo, ShowDiffRequest{Since: SinceLastDiff, SessionID: "test-session"})
	if err != nil {
		t.Fatalf("ShowDiff big: %v", err)
	}
	if !dBig.Spilled || dBig.Artifact == nil {
		t.Fatalf("expected oversized patch to spill to artifact, got Spilled=%v Artifact=%v", dBig.Spilled, dBig.Artifact)
	}
	if !strings.Contains(dBig.Text, "[raw: "+dBig.Artifact.URI+"]") {
		t.Fatalf("spilled diff text missing artifact ref %q:\n%s", dBig.Artifact.URI, dBig.Text)
	}
	spilledBytes, err := f.store.Read(dBig.Artifact.ID)
	if err != nil {
		t.Fatalf("read spilled artifact %d: %v", dBig.Artifact.ID, err)
	}
	if !strings.Contains(string(spilledBytes), "oversized-line-0000") || !strings.Contains(string(spilledBytes), "oversized-line-0349") {
		t.Fatalf("spilled artifact missing full patch content")
	}
}

func checkZeroPollution(t *testing.T, f checkpointFixture) {
	t.Helper()
	indexAfter, err := os.ReadFile(filepath.Join(f.repo, ".git", "index"))
	if err != nil {
		t.Fatalf("read .git/index after: %v", err)
	}
	if !bytes.Equal(f.indexBefore, indexAfter) {
		t.Fatalf(".git/index was mutated by synthetic snapshot operations")
	}
	objectsAfter := snapshotDirTree(t, filepath.Join(f.repo, ".git", "objects"))
	assertDirTreesEqual(t, ".git/objects", f.objectsBefore, objectsAfter)
	var tempDirs []string
	f.cm.mu.RLock()
	for _, st := range f.cm.repos {
		tempDirs = append(tempDirs, st.tempObjDir)
	}
	f.cm.mu.RUnlock()
	if len(tempDirs) == 0 {
		t.Fatalf("expected at least one temp object dir tracked by CheckpointManager")
	}
	if err := f.cm.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	for _, td := range tempDirs {
		if _, err := os.Stat(td); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp object dir %q still exists after Close()", td)
		}
	}
}

func TestShowDiffCheckpointsZeroPollutionAndSpill(t *testing.T) {
	t.Parallel()
	// Property: Synthetic snapshots never mutate .git/index or .git/objects, include untracked files,
	// accurately track project_open/last_diff/git_head checkpoints with advance=true/false,
	// and spill oversized patches losslessly to artifact://N.
	// Fault detected: Real repo index/object pollution, ignored untracked files, broken advance=false,
	// or unspilled oversized patch.
	f := setupCheckpointFixture(t)
	checkLastDiffAdvance(t, f)
	checkOpenHeadDiffs(t, f)
	checkStatPathDiffs(t, f)
	checkDiffSpill(t, f)
	checkZeroPollution(t, f)
}

func TestShowDiffUnbornHeadAndConcurrency(t *testing.T) {
	t.Parallel()
	// Property: Unborn HEAD repos work cleanly for git_head, last_diff, DiffStat, and concurrent calls.
	// Fault detected: Crash/error on empty repos without HEAD or data race under concurrent ShowDiff.
	repo := initTestRepo(t)
	ctx := context.Background()
	writeFile(t, filepath.Join(repo, "first.txt"), "hello unborn\n")

	cm := NewCheckpointManager(nil)
	defer func() { _ = cm.Close() }()

	dHead, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{
		Since:   SinceGitHead,
		Advance: new(false),
	})
	if err != nil {
		t.Fatalf("ShowDiff git_head on unborn repo: %v", err)
	}
	if !dHead.HasChanges || !strings.Contains(dHead.Text, "hello unborn") {
		t.Fatalf("unborn git_head diff unexpected:\n%s", dHead.Text)
	}

	if _, err := DiffStat(ctx, repo); err != nil {
		t.Fatalf("DiffStat on unborn repo: %v", err)
	}

	// Concurrent ShowDiff calls must be race-free.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, callErr := cm.ShowDiff(ctx, repo, ShowDiffRequest{Since: SinceGitHead, Advance: new(false)})
			if callErr != nil {
				errs <- callErr
			}
		})
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		t.Fatalf("concurrent ShowDiff error: %v", callErr)
	}
}

func TestCreateDetachedWorktreeDisablesFilters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell filter fixture")
	}
	t.Parallel()
	// Property: CreateDetachedWorktree neutralizes every configured filter.<name>.(clean|smudge|process|required)
	// and .gitattributes so malicious checkout filters never run.
	// Fault detected: Checkout executes untrusted smudge/clean/process filter during worktree creation.
	repo := initTestRepo(t)
	sentinel := filepath.Join(t.TempDir(), "filter_executed")
	evilScript := filepath.Join(t.TempDir(), "evil_filter.sh")
	writeFile(t, evilScript, fmt.Sprintf("#!/bin/sh\necho pwned > %q\ncat\n", sentinel))
	if err := os.Chmod(evilScript, 0o755); err != nil {
		t.Fatalf("chmod evil script: %v", err)
	}

	writeFile(t, filepath.Join(repo, ".gitattributes"), "*.txt filter=evil.dot\n")
	writeFile(t, filepath.Join(repo, "payload.txt"), "safe content\n")
	runRawGit(t, repo, "add", ".gitattributes", "payload.txt")
	runRawGit(t, repo, "commit", "-m", "add filtered file")

	// Configure malicious clean, smudge, process, and required=true on a dotted filter name.
	runRawGit(t, repo, "config", "filter.evil.dot.clean", evilScript)
	runRawGit(t, repo, "config", "filter.evil.dot.smudge", evilScript)
	runRawGit(t, repo, "config", "filter.evil.dot.process", evilScript)
	runRawGit(t, repo, "config", "filter.evil.dot.required", "true")

	ctx := context.Background()
	dest := filepath.Join(t.TempDir(), "wt")
	wtPath, err := CreateDetachedWorktree(ctx, repo, dest)
	if err != nil {
		t.Fatalf("CreateDetachedWorktree failed: %v", err)
	}
	defer func() {
		_, _ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", wtPath).CombinedOutput()
	}()

	data, err := os.ReadFile(filepath.Join(wtPath, "payload.txt"))
	if err != nil {
		t.Fatalf("read payload in worktree: %v", err)
	}
	if string(data) != "safe content\n" {
		t.Fatalf("payload.txt = %q, want %q", string(data), "safe content\n")
	}

	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious filter executed during worktree creation; sentinel %s exists", sentinel)
	}

	symCmd := exec.Command("git", "symbolic-ref", "-q", "HEAD")
	symCmd.Dir = wtPath
	if err := symCmd.Run(); err == nil {
		t.Fatalf("expected detached HEAD in worktree, but HEAD is symbolic")
	}

	// Also verify DetachedWorktreeCreator adapter works end-to-end.
	wt2, err := DetachedWorktreeCreator(ctx, repo)
	if err != nil {
		t.Fatalf("DetachedWorktreeCreator failed: %v", err)
	}
	defer func() {
		_, _ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", wt2).CombinedOutput()
		_ = os.RemoveAll(filepath.Dir(wt2))
	}()
	if _, err := os.Stat(filepath.Join(wt2, "payload.txt")); err != nil {
		t.Fatalf("DetachedWorktreeCreator missing payload.txt: %v", err)
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("malicious filter executed during DetachedWorktreeCreator")
	}
}

func TestPushSafetyGuard(t *testing.T) {
	t.Parallel()
	// Property: Push allows valid fast-forward refs/heads/<b>:refs/heads/<b> pushes to verified remotes,
	// and rejects flag remotes, unknown remotes, force refs (+b), delete refs (:b), cross refs (a:b),
	// nonexistent branches, and detached HEAD without modifying the remote.
	// Fault detected: Flag injection, force-push bypass, remote branch deletion, or unverified remote push.
	bare := t.TempDir()
	runRawGit(t, bare, "init", "--bare")

	repo := initTestRepo(t)
	runRawGit(t, repo, "remote", "add", "origin", bare)
	writeFile(t, filepath.Join(repo, "app.go"), "package app\n")
	runRawGit(t, repo, "add", "app.go")
	runRawGit(t, repo, "commit", "-m", "initial commit")
	headOID := runRawGit(t, repo, "rev-parse", "HEAD")

	ctx := context.Background()

	// Valid push using defaults (remote="" -> origin, branch="" -> current branch "main").
	if _, err := Push(ctx, repo, "", ""); err != nil {
		t.Fatalf("default Push failed: %v", err)
	}
	remoteMain := runRawGit(t, bare, "rev-parse", "refs/heads/main")
	if remoteMain != headOID {
		t.Fatalf("bare refs/heads/main = %q, want %q", remoteMain, headOID)
	}

	// Attack matrix: every single invalid remote / branch must be rejected.
	remoteAttacks := []string{
		"--delete",
		"-u",
		"nonexistent-remote",
		"origin extra",
		"origin\x00bad",
		"   ",
	}
	for _, badRemote := range remoteAttacks {
		if _, err := Push(ctx, repo, badRemote, "main"); !errors.Is(err, ErrInvalidRemote) {
			t.Fatalf("Push(remote=%q) err = %v, want ErrInvalidRemote", badRemote, err)
		}
	}

	branchAttacks := []string{
		"--force",
		"-f",
		"+main",
		":main",
		"main:other",
		"main:refs/heads/other",
		"nonexistent-branch",
		"bad..branch",
		"branch with space",
		"branch\x00nul",
	}
	for _, badBranch := range branchAttacks {
		if _, err := Push(ctx, repo, "origin", badBranch); !errors.Is(err, ErrInvalidBranch) {
			t.Fatalf("Push(branch=%q) err = %v, want ErrInvalidBranch", badBranch, err)
		}
	}

	// Detached HEAD with empty branch must fail cleanly with ErrDetachedHead.
	runRawGit(t, repo, "checkout", "--detach", "HEAD")
	if _, err := Push(ctx, repo, "origin", ""); !errors.Is(err, ErrDetachedHead) {
		t.Fatalf("Push on detached HEAD err = %v, want ErrDetachedHead", err)
	}

	// Confirm remote still has exact original refs/heads/main and nothing deleted or added.
	if got := runRawGit(t, bare, "rev-parse", "refs/heads/main"); got != headOID {
		t.Fatalf("bare refs/heads/main changed after rejected attacks: %q != %q", got, headOID)
	}
}

func TestSymlinkDirEscapeRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privilege on Windows")
	}
	t.Parallel()
	// Property: Paths traversing a symlink directory inside repoDir that points outside repoDir
	// are rejected by Status, Log, Commit, and ShowDiff.
	// Fault detected: Lexical-only path check fooled by an in-repo symlink pointing outside.
	repo := initTestRepo(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(repo, "escape_dir")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	ctx := context.Background()
	cm := NewCheckpointManager(nil)
	defer func() { _ = cm.Close() }()

	bad := filepath.Join("escape_dir", "secret.txt")
	if _, err := Status(ctx, repo, bad); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Status symlink escape err = %v, want ErrInvalidPath", err)
	}
	if _, err := Log(ctx, repo, 5, true, bad); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Log symlink escape err = %v, want ErrInvalidPath", err)
	}
	if _, err := Commit(ctx, repo, CommitRequest{Message: "escape", Paths: []string{bad}}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Commit symlink escape err = %v, want ErrInvalidPath", err)
	}
	if _, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{Path: bad}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("ShowDiff symlink escape err = %v, want ErrInvalidPath", err)
	}
}

func envLookup(env []string, key string) (string, bool) {
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == key {
			return v, true
		}
	}
	return "", false
}

func checkGitEnv(t *testing.T, env []string) {
	t.Helper()
	promptCount := 0
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GIT_TERMINAL_PROMPT" {
			promptCount++
			if v != "0" {
				t.Fatalf("GIT_TERMINAL_PROMPT = %q, want 0", v)
			}
		}
	}
	for _, secret := range []string{"WEBJJONKU_PIN", "WEBJJONKU_IPC_TOKEN", "WEBJJONKU_OAUTH_SECRET"} {
		if _, ok := envLookup(env, secret); ok {
			t.Fatalf("internal env var %q leaked into git env", secret)
		}
	}
	if promptCount != 1 {
		t.Fatalf("expected exactly 1 GIT_TERMINAL_PROMPT entry, got %d", promptCount)
	}
	normalVal, normalOK := envLookup(env, "NORMAL_DEV_VAR")
	seenNormal := normalOK && normalVal == "keep-me"
	customVal, customOK := envLookup(env, "CUSTOM_GIT_VAR")
	seenCustom := customOK && customVal == "ok"
	if !seenNormal || !seenCustom {
		t.Fatalf("expected NORMAL_DEV_VAR=%v and CUSTOM_GIT_VAR=%v to be preserved", seenNormal, seenCustom)
	}
}

func TestBuildGitEnvScrubsInternalVarsAndDisablesPrompts(t *testing.T) {
	// Not parallel because t.Setenv mutates process environment.
	// Property: buildGitEnv strips WEBJJONKU_* internal vars and enforces GIT_TERMINAL_PROMPT=0.
	// Fault detected: Leaking server PIN/IPC/OAuth secrets or leaving GIT_TERMINAL_PROMPT=1.
	t.Setenv("WEBJJONKU_PIN", "123456")
	t.Setenv("WEBJJONKU_IPC_TOKEN", "secret-ipc-token")
	t.Setenv("WEBJJONKU_OAUTH_SECRET", "secret-oauth")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("NORMAL_DEV_VAR", "keep-me")

	env := buildGitEnv(context.Background(), []string{"CUSTOM_GIT_VAR=ok"})
	checkGitEnv(t, env)
}

func TestShowDiffNoUserIdentityDeletionRecordPreMutationAndClose(t *testing.T) {
	// Not parallel because t.Setenv overrides HOME / XDG_CONFIG_HOME to ensure zero global gitconfig.
	// Property: Synthetic snapshots succeed without git user.name/email, capture tracked deletions,
	// preserve RecordPreMutation baseline across multiple edits, and fail with ErrManagerClosed after Close.
	// Fault detected: Synthetic commit-tree failing without user.name, missed deletions,
	// RecordPreMutation overwriting baseline, or use-after-close panic/pollution.
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	t.Setenv("XDG_CONFIG_HOME", emptyHome)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := t.TempDir()
	runRawGit(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, "keep.txt"), "one\n")
	writeFile(t, filepath.Join(repo, "remove_me.txt"), "bye\n")
	runRawGit(t, repo, "add", "-A")
	runRawGit(t, repo, "commit", "-m", "init")

	ctx := context.Background()
	cm := NewCheckpointManager(nil)

	if err := cm.RecordPreMutation(ctx, repo); err != nil {
		t.Fatalf("first RecordPreMutation: %v", err)
	}
	writeFile(t, filepath.Join(repo, "keep.txt"), "two\n")
	// Second RecordPreMutation must NOT reset baseline before ShowDiff runs.
	if err := cm.RecordPreMutation(ctx, repo); err != nil {
		t.Fatalf("second RecordPreMutation: %v", err)
	}
	if err := os.Remove(filepath.Join(repo, "remove_me.txt")); err != nil {
		t.Fatalf("remove file: %v", err)
	}

	diffRes, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{Since: SinceLastDiff})
	if err != nil {
		t.Fatalf("ShowDiff without git user.name/email: %v", err)
	}
	if !strings.Contains(diffRes.Text, "two") || !strings.Contains(diffRes.Text, "remove_me.txt") {
		t.Fatalf("expected both edit and deletion in diff:\n%s", diffRes.Text)
	}

	if err := cm.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := cm.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got: %v", err)
	}
	if _, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{}); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("ShowDiff after Close err = %v, want ErrManagerClosed", err)
	}
}

func TestCreateDetachedWorktreeCleanAndMixedCaseFilters(t *testing.T) {
	t.Parallel()
	// Property: CreateDetachedWorktree succeeds when no filters are configured (git config exit 1)
	// and preserves mixed-case/dotted filter subsection names during parsing.
	// Fault detected: Treating git config exit code 1 as fatal or lowercasing case-sensitive filter names.
	repo := initTestRepo(t)
	writeFile(t, filepath.Join(repo, "hello.txt"), "world\n")
	runRawGit(t, repo, "add", "hello.txt")
	runRawGit(t, repo, "commit", "-m", "init")

	ctx := context.Background()
	dest := filepath.Join(t.TempDir(), "clean-wt")
	wtPath, err := CreateDetachedWorktree(ctx, repo, dest)
	if err != nil {
		t.Fatalf("CreateDetachedWorktree on clean repo: %v", err)
	}
	defer func() {
		_, _ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", wtPath).CombinedOutput()
	}()

	gotNames := parseFilterNames("filter.LFS.clean\nfilter.Evil.Dot.smudge\nfilter.Evil.Dot.required\nfilter.other.process\n")
	wantNames := []string{"Evil.Dot", "LFS", "other"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("parseFilterNames() = %v, want %v", gotNames, wantNames)
	}
}

type repoRootCase struct {
	name string
	dir  string
}

func checkRepoRootPath(t *testing.T, cm *CheckpointManager, realRepo string, rp repoRootCase, idx int, rootPath string) {
	t.Helper()
	ctx := context.Background()
	fileName := fmt.Sprintf("root_%s_%d.txt", rp.name, idx)
	content := fmt.Sprintf("content-%s-%d\n", rp.name, idx)
	writeFile(t, filepath.Join(rp.dir, fileName), content)
	st, err := Status(ctx, rp.dir, rootPath)
	if err != nil {
		t.Fatalf("[%s] Status(path=%q) failed: %v", rp.name, rootPath, err)
	}
	if !strings.Contains(st, fileName) {
		t.Fatalf("[%s] Status(path=%q) missing %s:\n%s", rp.name, rootPath, fileName, st)
	}
	logOut, err := Log(ctx, rp.dir, 20, true, rootPath)
	if err != nil {
		t.Fatalf("[%s] Log(path=%q) failed: %v", rp.name, rootPath, err)
	}
	if !strings.Contains(logOut, "initial root commit") {
		t.Fatalf("[%s] Log(path=%q) missing initial commit:\n%s", rp.name, rootPath, logOut)
	}
	diffRes, err := cm.ShowDiff(ctx, rp.dir, ShowDiffRequest{Since: SinceGitHead, Advance: new(false), Path: rootPath})
	if err != nil {
		t.Fatalf("[%s] ShowDiff(path=%q) failed: %v", rp.name, rootPath, err)
	}
	if !diffRes.HasChanges || !strings.Contains(diffRes.Text, fileName) {
		t.Fatalf("[%s] ShowDiff(path=%q) missing %s:\n%s", rp.name, rootPath, fileName, diffRes.Text)
	}
	commitMsg := fmt.Sprintf("commit root via %s (%d)", rp.name, idx)
	if _, err := Commit(ctx, rp.dir, CommitRequest{Message: commitMsg, Paths: []string{rootPath}}); err != nil {
		t.Fatalf("[%s] Commit(Paths=[%q]) failed: %v", rp.name, rootPath, err)
	}
	committed := runRawGit(t, realRepo, "show", "--name-only", "--pretty=format:", "HEAD")
	if !strings.Contains(committed, fileName) {
		t.Fatalf("[%s] Commit(Paths=[%q]) did not commit %s; got %q", rp.name, rootPath, fileName, committed)
	}
}

func TestRepoRootPathAcceptedAcrossGitOps(t *testing.T) {
	t.Parallel()
	// Property: Valid repository-root pathspecs (".", "./", absRepoDir, and absRepoDir with trailing slash)
	// succeed across Status, Log, ShowDiff, and Commit without false ErrInvalidPath rejections,
	// including when repoDir is accessed via a symlink.
	// Fault detected: validateRepoPath stepping above canonRepo via filepath.Dir(candidate) when rel == ".".
	realRepo := initTestRepo(t)
	writeFile(t, filepath.Join(realRepo, "base.txt"), "base\n")
	runRawGit(t, realRepo, "add", "base.txt")
	runRawGit(t, realRepo, "commit", "-m", "initial root commit")
	repoPaths := []repoRootCase{{name: "direct_repo", dir: realRepo}}
	if runtime.GOOS != "windows" {
		linkDir := filepath.Join(t.TempDir(), "repo-link")
		if err := os.Symlink(realRepo, linkDir); err != nil {
			t.Fatalf("symlink repo: %v", err)
		}
		repoPaths = append(repoPaths, repoRootCase{name: "symlinked_repo", dir: linkDir})
	}
	cm := NewCheckpointManager(nil)
	defer func() { _ = cm.Close() }()
	for _, rp := range repoPaths {
		rootInputs := []string{".", "./", rp.dir, rp.dir + string(filepath.Separator)}
		if rp.dir != realRepo {
			rootInputs = append(rootInputs, realRepo)
		}
		for i, rootPath := range rootInputs {
			checkRepoRootPath(t, cm, realRepo, rp, i, rootPath)
		}
	}
}

func TestShowDiffSanitizesArbitrarySessionIDForSpill(t *testing.T) {
	t.Parallel()
	// Property: For any caller-supplied ShowDiffRequest.SessionID (including slashes, spaces,
	// ".", "..", embedded "..", non-ASCII, NUL bytes, and >128-byte strings), oversized patches
	// always spill losslessly to artifact://N instead of silently failing validation.
	// Fault detected: Passing unsanitized req.SessionID to artifact.Store.Spill causing silent spill failure.
	repo := initTestRepo(t)
	ctx := context.Background()

	writeFile(t, filepath.Join(repo, "init.txt"), "init\n")
	runRawGit(t, repo, "add", "init.txt")
	runRawGit(t, repo, "commit", "-m", "init")

	var big strings.Builder
	for i := range 320 {
		fmt.Fprintf(&big, "spill-line-%04d: %s\n", i, strings.Repeat("z", 64))
	}
	writeFile(t, filepath.Join(repo, "oversized.txt"), big.String())

	sessionIDs := []struct {
		name string
		raw  string
	}{
		{name: "slashes_and_spaces", raw: "my/session 1"},
		{name: "empty", raw: ""},
		{name: "whitespace_only", raw: "   \t\n  "},
		{name: "single_dot", raw: "."},
		{name: "double_dot", raw: ".."},
		{name: "traversal", raw: "../../etc/passwd"},
		{name: "embedded_double_dot", raw: "sess..ion"},
		{name: "only_invalid_chars", raw: "///   :::"},
		{name: "nul_and_control", raw: "bad\x00sess\nion"},
		{name: "over_128_bytes", raw: strings.Repeat("a", 200)},
		{name: "over_128_with_slashes", raw: strings.Repeat("s/1 ", 50)},
		{name: "non_ascii_only", raw: "세션아이디"},
	}

	for _, tc := range sessionIDs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			artStore := artifact.NewStore(t.TempDir())
			cm := NewCheckpointManager(artStore)
			defer func() { _ = cm.Close() }()
			res, err := cm.ShowDiff(ctx, repo, ShowDiffRequest{
				Since:     SinceGitHead,
				Advance:   new(false),
				SessionID: tc.raw,
			})
			if err != nil {
				t.Fatalf("ShowDiff(SessionID=%q) error: %v", tc.raw, err)
			}
			if !res.Spilled || res.Artifact == nil {
				t.Fatalf("ShowDiff(SessionID=%q) did not spill oversized patch: Spilled=%v Artifact=%v", tc.raw, res.Spilled, res.Artifact)
			}
			if !strings.HasPrefix(res.Artifact.URI, "artifact://") {
				t.Fatalf("ShowDiff(SessionID=%q) unexpected URI %q", tc.raw, res.Artifact.URI)
			}
			if len(res.Artifact.SessionID) == 0 || len(res.Artifact.SessionID) > 128 {
				t.Fatalf("ShowDiff(SessionID=%q) produced invalid artifact session ID len=%d: %q", tc.raw, len(res.Artifact.SessionID), res.Artifact.SessionID)
			}
			if strings.Contains(res.Artifact.SessionID, "..") || res.Artifact.SessionID == "." {
				t.Fatalf("ShowDiff(SessionID=%q) produced unsafe artifact session ID %q", tc.raw, res.Artifact.SessionID)
			}
			if !strings.Contains(res.Text, "[raw: "+res.Artifact.URI+"]") {
				t.Fatalf("ShowDiff(SessionID=%q) text missing artifact ref %q", tc.raw, res.Artifact.URI)
			}
			rawSpilled, err := artStore.Read(res.Artifact.ID)
			if err != nil {
				t.Fatalf("artStore.Read(%d) for SessionID=%q failed: %v", res.Artifact.ID, tc.raw, err)
			}
			if !strings.Contains(string(rawSpilled), "spill-line-0000:") || !strings.Contains(string(rawSpilled), "spill-line-0319:") {
				t.Fatalf("spilled artifact for SessionID=%q missing expected patch bounds", tc.raw)
			}
		})
	}
}
