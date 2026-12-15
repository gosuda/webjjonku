package mcpserver

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"gosuda.org/webjjonku/internal/workspace"
)

func TestProjectRootRequiresDurableSelection(t *testing.T) {
	t.Parallel()
	for _, selected := range []string{"default", "saved"} {
		t.Run(selected, func(t *testing.T) {
			t.Parallel()
			checkDurableSelection(t, selected)
		})
	}
}

func checkDurableSelection(t *testing.T, selected string) {
	t.Helper()
	const chat = "c_000000000098"
	base := t.TempDir()
	other := t.TempDir()
	configDir := t.TempDir()
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: configDir, Config: chatIsoConfig(base, other)()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	roots := rt.Workspace().Roots()
	selectRoot := func(path string) bool {
		t.Helper()
		result := callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": chat, "path": path})
		return !result.IsError
	}
	before, next := roots[0], roots[1]
	if selected == "saved" {
		if !selectRoot(next) {
			t.Fatal("initial switch failed")
		}
		before, next = next, before
	}
	rt.Workspace().AckWorkspaceChangedFor(chat)
	resume := pauseChatStorage(t, configDir)
	if selectRoot(next) {
		t.Error("reported success while the chat directory was unavailable")
	}
	if got := rt.ActiveRootFor(chat); got != before || rt.Workspace().WorkspaceChangedFor(chat) {
		t.Errorf("failed switch changed the live root: got %q, want %q", got, before)
	}
	resume()
	assertReopenedChatRoot(t, configDir, chat, roots, before)
	if !selectRoot(next) {
		t.Fatal("switch still failed after storage recovered")
	}
	assertReopenedChatRoot(t, configDir, chat, roots, next)
}

func pauseChatStorage(t *testing.T, configDir string) func() {
	t.Helper()
	dir := filepath.Join(configDir, "chats")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".offline", dir); err != nil {
			t.Fatal(err)
		}
	}
}

func assertReopenedChatRoot(t *testing.T, dir, chat string, roots []string, want string) {
	t.Helper()
	ws, err := workspace.NewManager(roots, roots[0])
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	NewSessionStore(dir, nil, nil).TouchAndHydrate(chat, ws)
	if got := ws.ActiveRootFor(chat); got != want {
		t.Fatalf("reopened root = %q, want %q", got, want)
	}
}

func TestChatSelectionRejectsInvalidatedSave(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"detach", "replace", "remove", "close", "cancel", "vanish"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			checkInvalidatedSave(t, change)
		})
	}
}

func checkInvalidatedSave(t *testing.T, change string) {
	t.Helper()
	const chat = "c_000000000099"
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	store := NewSessionStore(dir, nil, func() time.Time {
		first.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return time.Now()
	})
	ws, err := workspace.NewManager([]string{t.TempDir(), t.TempDir()}, "", workspace.WithChatRootSaver(store.SaveActiveRoot))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	mt, err := ws.AttachMount(workspace.Mount{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	roots := ws.Roots()
	before := roots[1]
	initial := NewSessionStore(dir, nil, nil)
	saveChatSelection(t, initial, chat, before)
	initial.TouchAndHydrate(chat, ws)

	attempt, stop := context.WithCancel(ctx)
	defer stop()
	done := startChatSelection(attempt, ws, chat, mt.Root)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("save never reached storage")
	}
	wantErr := invalidateSelection(t, ws, mt, change, stop)
	close(release)
	if err := awaitChatSelection(t, ctx, done); !errors.Is(err, wantErr) {
		t.Fatalf("switch after %s: got %v, want %v", change, err, wantErr)
	}
	if change == "vanish" {
		if err := os.Mkdir(mt.Root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if change != "close" {
		if _, err := ws.AttachMount(mt); err != nil {
			t.Fatal(err)
		}
		store.TouchAndHydrate(chat, ws)
		if got := ws.ActiveRootFor(chat); got != before || ws.WorkspaceChangedFor(chat) {
			t.Errorf("rejected switch changed live root: got %q, want %q", got, before)
		}
	}
	assertReopenedChatRoot(t, dir, chat, roots, before)
}

func invalidateSelection(t *testing.T, ws *workspace.Manager, mt workspace.Mount, change string, cancel context.CancelFunc) error {
	t.Helper()
	var err error
	want := workspace.ErrOutsideWorkspace
	switch change {
	case "detach":
		err = ws.DetachMount(mt.ID)
	case "replace":
		_, err = ws.AttachMount(workspace.Mount{ID: mt.ID, Root: t.TempDir()})
	case "remove":
		err = ws.RemoveRoot(mt.Root)
	case "close":
		err = ws.Close()
		want = workspace.ErrClosed
	case "cancel":
		cancel()
		want = context.Canceled
	case "vanish":
		err = os.Remove(mt.Root)
		want = workspace.ErrRootNotFound
	}
	if err != nil {
		t.Fatal(err)
	}
	return want
}

func startChatSelection(ctx context.Context, ws *workspace.Manager, chat, root string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := ws.SetActiveRootFor(ctx, chat, root, false)
		done <- err
	}()
	return done
}

func awaitChatSelection(t *testing.T, ctx context.Context, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("chat selection did not finish")
		return ctx.Err()
	}
}

func TestChatSelectionLockWaitIsCancellableAndIndependent(t *testing.T) {
	t.Parallel()
	const blocked, other = "c_000000000100", "c_000000000101"
	dir := t.TempDir()
	entered := make(chan struct{})
	var first sync.Once
	store := NewSessionStore(dir, nil, func() time.Time {
		first.Do(func() { close(entered) })
		return time.Now()
	})
	ws, err := workspace.NewManager([]string{t.TempDir(), t.TempDir()}, "", workspace.WithChatRootSaver(store.SaveActiveRoot))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	roots := ws.Roots()
	saveChatSelection(t, NewSessionStore(dir, nil, nil), blocked, roots[0])
	_, _, path := store.sessionPaths(blocked)
	held := flock.New(path)
	if ok, err := held.TryLock(); err != nil || !ok {
		t.Fatalf("hold session lock: %v, %v", ok, err)
	}
	defer held.Unlock()
	ctx, finish := context.WithTimeout(t.Context(), 3*time.Second)
	defer finish()
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	done := startChatSelection(attempt, ws, blocked, roots[1])
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("blocked chat did not start saving")
	}
	if err := awaitChatSelection(t, ctx, startChatSelection(ctx, ws, other, roots[1])); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := awaitChatSelection(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked chat: got %v, want cancellation", err)
	}
	for chat, want := range map[string]string{blocked: roots[0], other: roots[1]} {
		if got := ws.ActiveRootFor(chat); got != want {
			t.Errorf("%s live root = %q, want %q", chat, got, want)
		}
		assertReopenedChatRoot(t, dir, chat, roots, want)
	}
}

func TestProjectRootAbortsWorktreeOnStorageFailure(t *testing.T) {
	const chat = "c_000000000102"
	repo, other, dir, temp := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, temp)
	}
	initGitRepoForChatTest(t, repo, map[string]string{"tracked": "content"})
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: dir, Config: chatIsoConfig(repo, other)()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, t.Context(), rt.Server())
	defer cleanup()
	roots := rt.Workspace().Roots()
	if callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{"chat_id": chat, "path": roots[1]}).IsError {
		t.Fatal("initial switch failed")
	}
	rt.Workspace().AckWorkspaceChangedFor(chat)
	list := func() string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", "-C", repo, "worktree", "list", "--porcelain").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	before := list()
	resume := pauseChatStorage(t, dir)
	result := callMCPTool(t, t.Context(), cs, "set_project_root", map[string]any{
		"chat_id": chat, "path": roots[0], "create_worktree": true,
	})
	resume()
	if !result.IsError {
		t.Error("reported worktree success during storage outage")
	}
	if after := list(); after != before {
		t.Errorf("failed switch changed Git worktrees: before %q, after %q", before, after)
	}
	if holders, err := filepath.Glob(filepath.Join(temp, "webjjonku-wt-*")); err != nil || len(holders) != 0 {
		t.Errorf("worktree holders after failure: %v, %v", holders, err)
	}
	if got := rt.Workspace().Roots(); !slices.Equal(got, roots) {
		t.Errorf("registered roots = %v, want %v", got, roots)
	}
	if got := rt.ActiveRootFor(chat); got != roots[1] || rt.Workspace().WorkspaceChangedFor(chat) {
		t.Errorf("failed worktree switch changed live root: got %q, want %q", got, roots[1])
	}
	assertReopenedChatRoot(t, dir, chat, roots, roots[1])
}

func TestChatExpiryCannotDeleteALockedSelection(t *testing.T) {
	t.Parallel()
	store := NewSessionStore(t.TempDir(), nil, nil)
	const chat = "c_000000000119"
	saveChatSelection(t, store, chat, t.TempDir())
	dir, record, lock := store.sessionPaths(chat)
	stale := time.Now().Add(-2 * SessionDiskTTL)
	if err := os.Chtimes(record, stale, stale); err != nil {
		t.Fatal(err)
	}
	for i := range MaxDiskSessions {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	held := flock.New(lock)
	if ok, err := held.TryLock(); err != nil || !ok {
		t.Fatalf("hold session lock: %v, %v", ok, err)
	}
	store.pruneStaleDiskSessions(dir)
	if _, err := os.Stat(record); err != nil {
		t.Errorf("locked stale record was deleted: %v", err)
	}
	contender := flock.New(lock)
	if acquired, err := contender.TryLock(); err != nil {
		t.Errorf("contender TryLock: %v", err)
	} else if acquired {
		if err := contender.Unlock(); err != nil {
			t.Error(err)
		}
		t.Error("contender acquired the locked session lock")
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	store.pruneStaleDiskSessions(dir)
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unlocked stale record after prune: err = %v, want %v", err, os.ErrNotExist)
	}
}

func TestRejectedSessionPublicationLeavesNoStagedRecord(t *testing.T) {
	t.Parallel()
	const chat = "c_000000000129"
	dir := t.TempDir()
	roots := []string{t.TempDir(), t.TempDir()}
	for i, root := range roots {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		roots[i] = resolved
	}
	store := NewSessionStore(dir, nil, nil)
	saveChatSelection(t, store, chat, roots[1])
	chatDir := filepath.Join(dir, "chats")
	names := func() []string {
		t.Helper()
		entries, err := os.ReadDir(chatDir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range entries {
			names = append(names, f.Name())
		}
		return names
	}
	before := names()
	rejected := errors.New("selection cancelled before commit")
	err := store.SaveActiveRoot(t.Context(), chat, roots[0], func(commit func() error) error {
		if commit == nil {
			t.Fatal("publication did not stage an on-disk change")
		}
		return rejected
	})
	if !errors.Is(err, rejected) {
		t.Fatalf("rejected publication: got %v, want %v", err, rejected)
	}
	if !slices.Equal(names(), before) {
		t.Errorf("rejected publication changed chat directory: got %v, want %v", names(), before)
	}
	assertReopenedChatRoot(t, dir, chat, roots, roots[1])
}
