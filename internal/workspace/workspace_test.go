package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func mustMkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	return path
}

func mustWriteFile(t *testing.T, path, content string) string {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func mustEvalDir(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", path, err)
	}
	return resolved
}

func assertMgrInitial(t *testing.T, mgr *Manager, rootA string) {
	t.Helper()
	if got := mgr.ActiveRoot(); got != rootA {
		t.Fatalf("ActiveRoot() = %q, want %q", got, rootA)
	}
	if got := mgr.Roots(); len(got) != 1 || got[0] != rootA {
		t.Fatalf("Roots() = %v, want deduplicated [%q]", got, rootA)
	}
	if mgr.WorkspaceChanged() {
		t.Fatalf("WorkspaceChanged() should be false initially")
	}
}

func assertNoOpSwitch(t *testing.T, mgr *Manager, rootA string) {
	t.Helper()
	// Idempotent SetActiveRoot must NOT flip WorkspaceChanged.
	info, err := mgr.SetActiveRoot(context.Background(), rootA, false)
	if err != nil {
		t.Fatalf("SetActiveRoot same: %v", err)
	}
	if info.Path != rootA || info.Worktree {
		t.Fatalf("SetActiveRoot same = %+v, want {%q, false}", info, rootA)
	}
	if mgr.WorkspaceChanged() {
		t.Fatalf("WorkspaceChanged() flipped on no-op switch")
	}
}

func assertSubSwitch(t *testing.T, mgr *Manager, subA string) {
	t.Helper()
	// Switch to subdirectory inside allowed root succeeds and flips WorkspaceChanged.
	info, err := mgr.SetActiveRoot(context.Background(), subA, false)
	if err != nil {
		t.Fatalf("SetActiveRoot subA: %v", err)
	}
	if info.Path != subA || info.Worktree {
		t.Fatalf("SetActiveRoot subA = %+v", info)
	}
	if !mgr.WorkspaceChanged() {
		t.Fatalf("WorkspaceChanged() = false after switch, want true")
	}
	mgr.AckWorkspaceChanged()
	if mgr.WorkspaceChanged() {
		t.Fatalf("WorkspaceChanged() = true after Ack, want false")
	}
}

func assertOutsideRejected(t *testing.T, mgr *Manager, outside, subA string) {
	t.Helper()
	// Outside root must be rejected without mutating state.
	if _, err := mgr.SetActiveRoot(context.Background(), outside, false); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("SetActiveRoot outside err = %v, want ErrOutsideWorkspace", err)
	}
	if mgr.ActiveRoot() != subA || mgr.WorkspaceChanged() {
		t.Fatalf("failed SetActiveRoot mutated state: active=%q changed=%v", mgr.ActiveRoot(), mgr.WorkspaceChanged())
	}
}

func assertRemoveFallback(t *testing.T, mgr *Manager, rootA, rootB string) {
	t.Helper()
	// Add rootB, switch to it, then remove rootB -> activeRoot falls back to rootA.
	added, err := mgr.AddRoot(rootB)
	if err != nil || added != rootB {
		t.Fatalf("AddRoot(rootB) = (%q, %v), want (%q, nil)", added, err, rootB)
	}
	if _, err := mgr.SetActiveRoot(context.Background(), rootB, false); err != nil {
		t.Fatalf("SetActiveRoot(rootB): %v", err)
	}
	mgr.AckWorkspaceChanged()

	if err := mgr.RemoveRoot(rootB); err != nil {
		t.Fatalf("RemoveRoot(rootB): %v", err)
	}
	if got := mgr.ActiveRoot(); got != rootA {
		t.Fatalf("ActiveRoot after removing active rootB = %q, want %q", got, rootA)
	}
	if !mgr.WorkspaceChanged() {
		t.Fatalf("WorkspaceChanged() should be true when active root changes due to RemoveRoot")
	}
	if err := mgr.RemoveRoot(rootB); !errors.Is(err, ErrRootNotFound) {
		t.Fatalf("second RemoveRoot(rootB) err = %v, want ErrRootNotFound", err)
	}
}

func TestNewManagerLifecycleAndMultiRoot(t *testing.T) {
	t.Parallel()

	// Property: NewManager canonicalizes allowed roots, defaults activeRoot to roots[0],
	// enforces root containment on SetActiveRoot, tracks WorkspaceChanged only on change,
	// and updates activeRoot cleanly on RemoveRoot.
	// Seam: NewManager, Roots, ActiveRoot, AddRoot, RemoveRoot, SetActiveRoot, WorkspaceChanged, AckWorkspaceChanged.
	// Fault detected: dropped root validation, spurious WorkspaceChanged flag, or stale activeRoot after removal.

	base := mustEvalDir(t, t.TempDir())
	rootA := mustMkdir(t, filepath.Join(base, "repo-a"))
	subA := mustMkdir(t, filepath.Join(rootA, "sub"))
	rootB := mustMkdir(t, filepath.Join(base, "repo-b"))
	outside := mustMkdir(t, filepath.Join(base, "outside"))
	cfgDir := mustMkdir(t, filepath.Join(base, "wj-config"))
	regularFile := mustWriteFile(t, filepath.Join(base, "not-a-dir.txt"), "x")

	t.Run("empty_roots_allowed", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager(nil, "", WithConfigDir(cfgDir))
		if err != nil {
			t.Fatalf("NewManager empty: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		if got := mgr.ActiveRoot(); got != "" {
			t.Fatalf("ActiveRoot() = %q, want empty", got)
		}
		if got := mgr.Roots(); len(got) != 0 {
			t.Fatalf("Roots() = %v, want empty", got)
		}
	})

	t.Run("rejects_invalid_and_sensitive_roots", func(t *testing.T) {
		t.Parallel()
		badCases := []struct {
			name   string
			roots  []string
			active string
			want   error
		}{
			{name: "nonexistent", roots: []string{filepath.Join(base, "missing")}},
			{name: "regular_file", roots: []string{regularFile}},
			{name: "nul_byte", roots: []string{rootA + "\x00bad"}, want: ErrInvalidPath},
			{name: "sensitive_config_dir", roots: []string{cfgDir}, want: ErrSensitivePath},
			{name: "active_outside_roots", roots: []string{rootA}, active: outside, want: ErrOutsideWorkspace},
		}
		for _, tc := range badCases {
			mgr, err := NewManager(tc.roots, tc.active, WithConfigDir(cfgDir))
			if err == nil {
				_ = mgr.Close()
				t.Errorf("case %s: expected error, got nil", tc.name)
				continue
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("case %s: err = %v, want errors.Is(_, %v)", tc.name, err, tc.want)
			}
		}
	})

	t.Run("multi_root_switch_and_remove", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager([]string{rootA, rootA}, "", WithConfigDir(cfgDir))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer func() { _ = mgr.Close() }()

		assertMgrInitial(t, mgr, rootA)
		assertNoOpSwitch(t, mgr, rootA)
		assertSubSwitch(t, mgr, subA)
		assertOutsideRejected(t, mgr, outside, subA)
		assertRemoveFallback(t, mgr, rootA, rootB)
	})
}

func TestSetActiveRootWorktreeCreator(t *testing.T) {
	t.Parallel()

	// Property: SetActiveRoot with createWorktree=true delegates to WorktreeCreator,
	// registers and binds the returned directory, and rejects sensitive or missing worktrees.
	// Seam: NewManager, WithWorktreeCreator, SetActiveRoot.
	// Fault detected: worktree not added to allowed roots, Worktree flag false, or nil creator panic.

	base := mustEvalDir(t, t.TempDir())
	root := mustMkdir(t, filepath.Join(base, "main-repo"))
	wtDir := mustMkdir(t, filepath.Join(base, "detached-wt"))
	cfgDir := mustMkdir(t, filepath.Join(base, "wj-config"))

	t.Run("nil_creator_returns_error", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager([]string{root}, "", WithConfigDir(cfgDir))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer func() { _ = mgr.Close() }()
		if _, err := mgr.SetActiveRoot(context.Background(), root, true); err == nil {
			t.Fatalf("expected error when WorktreeCreator is nil")
		}
	})

	t.Run("creator_binds_and_allows_worktree", func(t *testing.T) {
		t.Parallel()
		var calledWith string
		creator := func(_ context.Context, rootPath string) (string, error) {
			calledWith = rootPath
			return wtDir, nil
		}
		mgr, err := NewManager([]string{root}, "", WithConfigDir(cfgDir), WithWorktreeCreator(creator))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer func() { _ = mgr.Close() }()

		info, err := mgr.SetActiveRoot(context.Background(), root, true)
		if err != nil {
			t.Fatalf("SetActiveRoot createWorktree: %v", err)
		}
		if calledWith != root {
			t.Fatalf("creator called with %q, want %q", calledWith, root)
		}
		if info.Path != wtDir || !info.Worktree {
			t.Fatalf("RootInfo = %+v, want {%q, true}", info, wtDir)
		}
		if mgr.ActiveRoot() != wtDir {
			t.Fatalf("ActiveRoot() = %q, want %q", mgr.ActiveRoot(), wtDir)
		}
		if !mgr.WorkspaceChanged() {
			t.Fatalf("WorkspaceChanged() = false, want true")
		}
		// Must be able to resolve and open files in the new worktree root.
		mustWriteFile(t, filepath.Join(wtDir, "hello.txt"), "wt")
		res, err := mgr.ResolvePath("hello.txt")
		if err != nil || !res.Exists || res.Root != wtDir {
			t.Fatalf("ResolvePath in worktree = (%+v, %v)", res, err)
		}
	})
}

func TestOpenRootPoolAndClose(t *testing.T) {
	t.Parallel()

	// Property: OpenRoot caches and reuses *os.Root handles for allowed roots,
	// enforces kernel containment, rejects outside roots, and closes all handles on Close/RemoveRoot.
	// Seam: OpenRoot, RemoveRoot, Close.
	// Fault detected: handle leak, missing containment check, or non-idempotent Close.

	base := mustEvalDir(t, t.TempDir())
	root := mustMkdir(t, filepath.Join(base, "ws"))
	outside := mustMkdir(t, filepath.Join(base, "outside"))
	cfgDir := mustMkdir(t, filepath.Join(base, "wj-config"))
	mustWriteFile(t, filepath.Join(root, "inside.txt"), "ok")
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "nope")

	mgr, err := NewManager([]string{root}, "", WithConfigDir(cfgDir))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	r1, err := mgr.OpenRoot("")
	if err != nil {
		t.Fatalf("OpenRoot default: %v", err)
	}
	r2, err := mgr.OpenRoot(root)
	if err != nil {
		t.Fatalf("OpenRoot explicit: %v", err)
	}
	if r1 != r2 {
		t.Fatalf("OpenRoot did not reuse cached *os.Root handle")
	}

	// Verify kernel-confined read succeeds inside and fails on traversal.
	f, err := r1.Open("inside.txt")
	if err != nil {
		t.Fatalf("os.Root.Open inside.txt: %v", err)
	}
	_ = f.Close()
	if f2, err := r1.Open("../outside/secret.txt"); err == nil {
		_ = f2.Close()
		t.Fatalf("os.Root.Open allowed parent escape")
	}

	if _, err := mgr.OpenRoot(outside); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("OpenRoot(outside) err = %v, want ErrOutsideWorkspace", err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close must be idempotent.
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Cached *os.Root must now be closed.
	if f3, err := r1.Open("inside.txt"); err == nil {
		_ = f3.Close()
		t.Fatalf("expected closed *os.Root to reject Open after Manager.Close()")
	}
	// Operations after Close must return ErrClosed.
	if _, err := mgr.OpenRoot(root); !errors.Is(err, ErrClosed) {
		t.Fatalf("OpenRoot after Close err = %v, want ErrClosed", err)
	}
	if _, err := mgr.ResolvePath("inside.txt"); !errors.Is(err, ErrClosed) {
		t.Fatalf("ResolvePath after Close err = %v, want ErrClosed", err)
	}
}

type resolveFixture struct {
	mgr         *Manager
	root        string
	root2       string
	outside     string
	outsideFile string
}

func setupResolve(t *testing.T) resolveFixture {
	t.Helper()
	base := mustEvalDir(t, t.TempDir())
	root := mustMkdir(t, filepath.Join(base, "ws"))
	root2 := mustMkdir(t, filepath.Join(base, "ws2"))
	outside := mustMkdir(t, filepath.Join(base, "outside"))
	cfgDir := mustMkdir(t, filepath.Join(root, ".internal-cfg"))
	mustWriteFile(t, filepath.Join(root, "a.txt"), "hello")
	mustWriteFile(t, filepath.Join(root2, "b.txt"), "world")
	outsideFile := mustWriteFile(t, filepath.Join(outside, "secret.txt"), "topsecret")

	mgr, err := NewManager([]string{root, root2}, root, WithConfigDir(cfgDir))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return resolveFixture{mgr: mgr, root: root, root2: root2, outside: outside, outsideFile: outsideFile}
}

func assertResolveInvalid(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Empty and NUL byte rejection.
	if _, err := fx.mgr.ResolvePath(""); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("empty path err = %v, want ErrEmptyPath", err)
	}
	if _, err := fx.mgr.ResolvePath("a.txt\x00.png"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("NUL path err = %v, want ErrInvalidPath", err)
	}
}

func assertResolveExisting(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Valid existing relative, missing leaf, and absolute in second root.
	res, err := fx.mgr.ResolvePath("a.txt")
	if err != nil || !res.Exists || res.Root != fx.root || res.RelPath != "a.txt" || res.AbsPath != filepath.Join(fx.root, "a.txt") {
		t.Fatalf("ResolvePath(a.txt) = (%+v, %v)", res, err)
	}
	resRoot2, err := fx.mgr.ResolvePath(filepath.Join(fx.root2, "b.txt"))
	if err != nil || !resRoot2.Exists || resRoot2.Root != fx.root2 || resRoot2.RelPath != "b.txt" {
		t.Fatalf("ResolvePath root2 = (%+v, %v)", resRoot2, err)
	}
}

func assertResolveMissing(t *testing.T, fx resolveFixture) {
	t.Helper()
	resMissing, err := fx.mgr.ResolvePath("newdir/sub/file.go")
	if err != nil || resMissing.Exists || resMissing.Root != fx.root || resMissing.RelPath != "newdir/sub/file.go" {
		t.Fatalf("ResolvePath missing = (%+v, %v)", resMissing, err)
	}
}

func assertResolveBlocked(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Direct parent escape blocked.
	if _, err := fx.mgr.ResolvePath("../outside/secret.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("parent escape err = %v, want ErrOutsideWorkspace", err)
	}
	if _, err := fx.mgr.ResolvePath(fx.outsideFile); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("abs outside err = %v, want ErrOutsideWorkspace", err)
	}

	// Sensitive path inside an allowed root is STILL blocked.
	if _, err := fx.mgr.ResolvePath(".internal-cfg/tokens.json"); !errors.Is(err, ErrSensitivePath) {
		t.Fatalf("sensitive path inside root err = %v, want ErrSensitivePath", err)
	}
}

func assertSymlinkEscape(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Symlink tests (skip only if OS denies symlink creation, e.g. unprivileged Windows).
	if err := os.Symlink(fx.outsideFile, filepath.Join(fx.root, "escape-link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on windows without privilege: %v", err)
		}
		t.Fatalf("create escape symlink: %v", err)
	}
	if _, err := fx.mgr.ResolvePath("escape-link"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlink escape err = %v, want ErrOutsideWorkspace", err)
	}
}

func assertDanglingEscape(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Dangling symlink pointing outside workspace MUST be blocked.
	if err := os.Symlink(filepath.Join(fx.outside, "nonexistent", "payload.txt"), filepath.Join(fx.root, "dangling-escape")); err != nil {
		t.Fatalf("create dangling escape symlink: %v", err)
	}
	if _, err := fx.mgr.ResolvePath("dangling-escape"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("dangling symlink escape err = %v, want ErrOutsideWorkspace", err)
	}
	if _, err := fx.mgr.ResolvePath("dangling-escape/child.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("dangling symlink child escape err = %v, want ErrOutsideWorkspace", err)
	}
}

func assertDanglingInside(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Dangling symlink pointing inside workspace is allowed with Exists == false.
	if err := os.Symlink(filepath.Join(fx.root, "future", "ok.txt"), filepath.Join(fx.root, "dangling-inside")); err != nil {
		t.Fatalf("create dangling inside symlink: %v", err)
	}
	resDangling, err := fx.mgr.ResolvePath("dangling-inside")
	if err != nil || resDangling.Exists || resDangling.RelPath != "future/ok.txt" {
		t.Fatalf("dangling inside = (%+v, %v), want Exists=false RelPath=future/ok.txt", resDangling, err)
	}
}

func assertDirlinkEscape(t *testing.T, fx resolveFixture) {
	t.Helper()
	// Directory symlink + ".." escape: ws/sub/dirlink -> outside, then "sub/dirlink/../outside/secret.txt".
	subDir := mustMkdir(t, filepath.Join(fx.root, "sub"))
	if err := os.Symlink(fx.outside, filepath.Join(subDir, "dirlink")); err != nil {
		t.Fatalf("create dirlink: %v", err)
	}
	if _, err := fx.mgr.ResolvePath("sub/dirlink/secret.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("dirlink escape err = %v, want ErrOutsideWorkspace", err)
	}
}

func assertHopBoundary(t *testing.T, fx resolveFixture) string {
	t.Helper()
	// Symlink hop boundary: exactly MaxSymlinkHops (16) succeeds; 17 fails with ErrSymlinkLoop.
	hopsDir := mustMkdir(t, filepath.Join(fx.root, "hops"))
	target := mustWriteFile(t, filepath.Join(hopsDir, "target.txt"), "end")
	prev := target
	for i := 1; i <= MaxSymlinkHops+1; i++ {
		link := filepath.Join(hopsDir, fmt.Sprintf("hop-%d", i))
		if err := os.Symlink(prev, link); err != nil {
			t.Fatalf("create hop %d: %v", i, err)
		}
		prev = link
	}
	res16, err := fx.mgr.ResolvePath(fmt.Sprintf("hops/hop-%d", MaxSymlinkHops))
	if err != nil || !res16.Exists || res16.RelPath != "hops/target.txt" {
		t.Fatalf("exact %d hops failed: (%+v, %v)", MaxSymlinkHops, res16, err)
	}
	if _, err := fx.mgr.ResolvePath(fmt.Sprintf("hops/hop-%d", MaxSymlinkHops+1)); !errors.Is(err, ErrSymlinkLoop) {
		t.Fatalf("%d hops err = %v, want ErrSymlinkLoop", MaxSymlinkHops+1, err)
	}
	return hopsDir
}

func assertSymlinkLoop(t *testing.T, fx resolveFixture, hopsDir string) {
	t.Helper()
	// Direct symlink cycle fails with ErrSymlinkLoop.
	loopA := filepath.Join(hopsDir, "loop-a")
	loopB := filepath.Join(hopsDir, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatalf("create loopA: %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatalf("create loopB: %v", err)
	}
	if _, err := fx.mgr.ResolvePath("hops/loop-a"); !errors.Is(err, ErrSymlinkLoop) {
		t.Fatalf("symlink loop err = %v, want ErrSymlinkLoop", err)
	}
}

func TestResolvePathContainmentAndSymlinks(t *testing.T) {
	t.Parallel()

	// Property: ResolvePath resolves relative and absolute paths within allowed roots,
	// blocks direct, symlink, dangling-symlink, and >MaxSymlinkHops escapes, and enforces sensitive denylist.
	// Seam: ResolvePath, MaxSymlinkHops.
	// Fault detected: symlink escape, dangling-symlink bypass, off-by-one symlink hop limit, or NUL byte bypass.

	fx := setupResolve(t)
	defer func() { _ = fx.mgr.Close() }()

	assertResolveInvalid(t, fx)
	assertResolveExisting(t, fx)
	assertResolveMissing(t, fx)
	assertResolveBlocked(t, fx)
	assertSymlinkEscape(t, fx)
	assertDanglingEscape(t, fx)
	assertDanglingInside(t, fx)
	assertDirlinkEscape(t, fx)
	hopsDir := assertHopBoundary(t, fx)
	assertSymlinkLoop(t, fx, hopsDir)
}

func TestSensitivePathDenylistCrossOS(t *testing.T) {
	t.Parallel()

	// Property: Sensitive path denylist blocks all specified credential/browser/config paths
	// on Linux (case-sensitive), macOS (case-insensitive), and Windows (case-insensitive, / and \),
	// without false-positiving on sibling prefix names.
	// Seam: isSensitivePathForEnv (cross-OS deterministic helper backing IsSensitivePath).
	// Fault detected: missing OS entry, wrong case sensitivity, or naive string prefix false positive.

	linuxEnv := sensitiveEnv{
		goos:      "linux",
		homeDir:   "/home/alice",
		configDir: "/home/alice/.config/webjjonku",
	}
	darwinEnv := sensitiveEnv{
		goos:      "darwin",
		homeDir:   "/Users/alice",
		configDir: "/Users/alice/.config/webjjonku",
	}
	windowsEnv := sensitiveEnv{
		goos:         "windows",
		homeDir:      `C:\Users\alice`,
		configDir:    `C:\Users\alice\.config\webjjonku`,
		localAppData: `C:\Users\alice\AppData\Local`,
		appData:      `C:\Users\alice\AppData\Roaming`,
	}

	cases := []struct {
		name string
		env  sensitiveEnv
		path string
		want bool
	}{
		// Cross-OS on Linux
		{name: "linux_ssh", env: linuxEnv, path: "/home/alice/.ssh/id_ed25519", want: true},
		{name: "linux_gnupg", env: linuxEnv, path: "/home/alice/.gnupg/secring.gpg", want: true},
		{name: "linux_aws", env: linuxEnv, path: "/home/alice/.aws/credentials", want: true},
		{name: "linux_gh", env: linuxEnv, path: "/home/alice/.config/gh/hosts.yml", want: true},
		{name: "linux_gcloud", env: linuxEnv, path: "/home/alice/.config/gcloud/credentials.db", want: true},
		{name: "linux_config_dir", env: linuxEnv, path: "/home/alice/.config/webjjonku/oauth.json", want: true},
		{name: "linux_kube", env: linuxEnv, path: "/home/alice/.kube/config", want: true},
		{name: "linux_docker", env: linuxEnv, path: "/home/alice/.docker/config.json", want: true},
		{name: "linux_npmrc", env: linuxEnv, path: "/home/alice/.npmrc", want: true},
		{name: "linux_netrc", env: linuxEnv, path: "/home/alice/.netrc", want: true},
		{name: "linux_git_credentials", env: linuxEnv, path: "/home/alice/.git-credentials", want: true},
		{name: "linux_chrome", env: linuxEnv, path: "/home/alice/.config/google-chrome/Default/Cookies", want: true},
		{name: "linux_chromium", env: linuxEnv, path: "/home/alice/.config/chromium/Local State", want: true},
		{name: "linux_keyrings", env: linuxEnv, path: "/home/alice/.local/share/keyrings/login.keyring", want: true},
		{name: "linux_shadow", env: linuxEnv, path: "/etc/shadow", want: true},
		{name: "linux_sudoers", env: linuxEnv, path: "/etc/sudoers", want: true},
		{name: "linux_case_sensitive_non_match", env: linuxEnv, path: "/home/alice/.SSH/id_rsa", want: false},
		{name: "linux_prefix_sibling_allowed", env: linuxEnv, path: "/home/alice/.ssh_public/key.pub", want: false},
		{name: "linux_normal_project", env: linuxEnv, path: "/home/alice/projects/app/main.go", want: false},

		// macOS (case-insensitive)
		{name: "darwin_keychains", env: darwinEnv, path: "/Users/alice/library/keychains/login.keychain-db", want: true},
		{name: "darwin_chrome", env: darwinEnv, path: "/Users/alice/Library/Application Support/Google/Chrome/Default", want: true},
		{name: "darwin_ssh_upper", env: darwinEnv, path: "/Users/ALICE/.SSH/id_rsa", want: true},
		{name: "darwin_shadow", env: darwinEnv, path: "/etc/shadow", want: true},
		{name: "darwin_private_shadow", env: darwinEnv, path: "/private/etc/shadow", want: true},
		{name: "darwin_sudoers", env: darwinEnv, path: "/etc/sudoers", want: true},
		{name: "darwin_normal_project", env: darwinEnv, path: "/Users/alice/src/webjjonku", want: false},

		// Windows (case-insensitive, mixed separators)
		{name: "win_chrome", env: windowsEnv, path: `c:\users\alice\appdata\local\google\chrome\user data\default`, want: true},
		{name: "win_edge", env: windowsEnv, path: `C:/Users/alice/AppData/Local/Microsoft/Edge/User Data/Cookies`, want: true},
		{name: "win_brave", env: windowsEnv, path: `C:\Users\alice\AppData\Local\BraveSoftware\Brave-Browser\User Data`, want: true},
		{name: "win_appdata_wj", env: windowsEnv, path: `C:\Users\alice\AppData\Roaming\webjjonku\config.json`, want: true},
		{name: "win_system32_config", env: windowsEnv, path: `C:\Windows\System32\config\SAM`, want: true},
		{name: "win_ssh", env: windowsEnv, path: `C:\Users\alice\.ssh\id_ed25519`, want: true},
		{name: "win_normal_project", env: windowsEnv, path: `C:\Users\alice\work\repo\main.go`, want: false},
	}

	for _, tc := range cases {
		if got := isSensitivePathForEnv(tc.path, tc.env); got != tc.want {
			t.Errorf("case %s (%q on %s): got %v, want %v", tc.name, tc.path, tc.env.goos, got, tc.want)
		}
	}
}

func TestCheckWriteAllowedNoShellGitGuard(t *testing.T) {
	t.Parallel()

	// Property: Under allowShell==false, CheckWriteAllowed blocks .git/config*, .git/hooks/**,
	// .git/modules/**/{config*,hooks/**} (case-insensitive), and any NTFS ADS (':') under .git;
	// under allowShell==true, those writes are permitted while NUL bytes remain blocked.
	// Seam: CheckWriteAllowed.
	// Fault detected: case bypass, submodule bypass, NTFS ADS bypass, or false-positive on .gitignore.

	blockedUnderNoShell := []string{
		".git/config",
		".git/config.local",
		".git/config.lock",
		".GIT/CONFIG",
		".git/hooks",
		".git/hooks/pre-commit",
		".git/Hooks/post-checkout",
		".git/hooks/nested/run.sh",
		".git/modules/sub/config",
		".git/modules/sub/config.worktree",
		".git/modules/org/sub/hooks",
		".git/modules/org/sub/hooks/pre-push",
		`\.git\hooks\pre-commit`,
		`sub/../.git/config`,
		"nested/.git/hooks/pre-commit",
		".git:stream",
		".GIT:ads",
		".git/config:stream",
		".git/hooks/pre-commit:ads",
		".git/HEAD:ads",
		".git/modules/sub/HEAD:stream",
	}
	for _, p := range blockedUnderNoShell {
		if err := CheckWriteAllowed(p, false); !errors.Is(err, ErrWriteDenied) {
			t.Errorf("CheckWriteAllowed(%q, false) = %v, want ErrWriteDenied", p, err)
		}
	}

	allowedUnderNoShell := []string{
		"main.go",
		".gitignore",
		".gitattributes",
		".github/workflows/ci.yml",
		".git/HEAD",
		".git/objects/info/packs",
		".git/modules/sub/HEAD",
		"src/config.go",
		"internal/hooks/hook.go",
		`C:\repo\src\main.go`,
	}
	for _, p := range allowedUnderNoShell {
		if err := CheckWriteAllowed(p, false); err != nil {
			t.Errorf("CheckWriteAllowed(%q, false) = %v, want nil", p, err)
		}
	}

	// When allowShell==true, .git/config and .git/hooks are permitted.
	for _, p := range []string{".git/config", ".git/hooks/pre-commit", ".git/modules/sub/config"} {
		if err := CheckWriteAllowed(p, true); err != nil {
			t.Errorf("CheckWriteAllowed(%q, true) = %v, want nil", p, err)
		}
	}

	// NUL byte is always rejected regardless of allowShell.
	if err := CheckWriteAllowed("foo\x00bar", true); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("CheckWriteAllowed NUL with allowShell=true = %v, want ErrInvalidPath", err)
	}
}

func TestManagerConcurrentAccess(t *testing.T) {
	t.Parallel()

	// Property: Concurrent reads, root opens, resolution, and active root switches must be race-free.
	// Seam: Manager methods under -race.
	// Fault detected: unsynchronized map/slice/flag access.

	base := mustEvalDir(t, t.TempDir())
	rootA := mustMkdir(t, filepath.Join(base, "a"))
	rootB := mustMkdir(t, filepath.Join(base, "b"))
	cfgDir := mustMkdir(t, filepath.Join(base, "cfg"))
	mustWriteFile(t, filepath.Join(rootA, "f.txt"), "a")
	mustWriteFile(t, filepath.Join(rootB, "f.txt"), "b")

	mgr, err := NewManager([]string{rootA, rootB}, rootA, WithConfigDir(cfgDir))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				if (id+i)%2 == 0 {
					_, _ = mgr.SetActiveRoot(context.Background(), rootA, false)
				} else {
					_, _ = mgr.SetActiveRoot(context.Background(), rootB, false)
				}
				_ = mgr.ActiveRoot()
				_ = mgr.Roots()
				_ = mgr.WorkspaceChanged()
				mgr.AckWorkspaceChanged()
				if _, err := mgr.OpenRoot(""); err != nil {
					t.Errorf("OpenRoot failed: %v", err)
				}
				if _, err := mgr.ResolvePath("f.txt"); err != nil {
					t.Errorf("ResolvePath failed: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestUncreatedConfigDirUnderSymlinkedParentDenied(t *testing.T) {
	t.Parallel()

	// Property: An uncreated configDir whose parent is a symlink MUST still be canonicalized
	// into the sensitive-path denylist so ResolvePath rejects paths under it via the real parent.
	// Seam: NewManager, WithConfigDir, ResolvePath.
	// Fault detected: filepath.EvalSymlinks failing on missing leaf and dropping configDir from extraDenied.

	base := mustEvalDir(t, t.TempDir())
	realParent := mustMkdir(t, filepath.Join(base, "real-parent"))
	symParent := filepath.Join(base, "sym-parent")
	if err := os.Symlink(realParent, symParent); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on windows without privilege: %v", err)
		}
		t.Fatalf("create symParent: %v", err)
	}

	// Config dir does not exist on disk yet, and is specified via the symlinked parent.
	uncreatedCfg := filepath.Join(symParent, "webjjonku-cfg")

	mgr, err := NewManager([]string{realParent}, "", WithConfigDir(uncreatedCfg))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	if _, err := mgr.ResolvePath("webjjonku-cfg/oauth.json"); !errors.Is(err, ErrSensitivePath) {
		t.Fatalf("ResolvePath(webjjonku-cfg/oauth.json) = %v, want ErrSensitivePath", err)
	}
	if _, err := mgr.ResolvePath("webjjonku-cfg"); !errors.Is(err, ErrSensitivePath) {
		t.Fatalf("ResolvePath(webjjonku-cfg) = %v, want ErrSensitivePath", err)
	}
}

func TestCheckWriteAllowedHardeningAndManagerMethod(t *testing.T) {
	t.Parallel()

	// Property: Both Manager.CheckWriteAllowed and package-level CheckWriteAllowed block
	// trailing dot/space Windows segment bypasses and .git/worktrees/{config*,hooks/**} under --no-shell,
	// while allowing benign worktree metadata like HEAD.
	// Seam: (*Manager).CheckWriteAllowed, CheckWriteAllowed.
	// Fault detected: missing Manager method, Win32 trailing dot/space bypass, or worktree hook/config bypass.

	base := mustEvalDir(t, t.TempDir())
	root := mustMkdir(t, filepath.Join(base, "repo"))
	cfgDir := mustMkdir(t, filepath.Join(base, "cfg"))
	mgr, err := NewManager([]string{root}, "", WithConfigDir(cfgDir))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	blocked := []string{
		".git./config",
		".git /config",
		".git/hooks./pre-commit",
		".git/config ",
		".git/config.",
		".git/config.local ",
		".git./hooks /post-checkout",
		".git.:stream",
		".git :ads",
		".git/worktrees/wt1/config",
		".git/worktrees/wt1/config.worktree",
		".git/worktrees/wt1/hooks",
		".git/worktrees/wt1/hooks/pre-commit",
		".git/worktrees/wt1/hooks./pre-commit",
		".git/worktrees/wt1/config.worktree ",
		".git/worktrees./wt1/config",
		".git/modules./sub/config",
		"nested/.git./worktrees/wt1/hooks/post-merge",
	}
	for _, p := range blocked {
		if err := CheckWriteAllowed(p, false); !errors.Is(err, ErrWriteDenied) {
			t.Errorf("CheckWriteAllowed(%q, false) = %v, want ErrWriteDenied", p, err)
		}
		if err := mgr.CheckWriteAllowed(p, false); !errors.Is(err, ErrWriteDenied) {
			t.Errorf("mgr.CheckWriteAllowed(%q, false) = %v, want ErrWriteDenied", p, err)
		}
	}

	allowed := []string{
		".git/worktrees/wt1/HEAD",
		".git/worktrees/wt1/gitdir",
		".git/worktrees/config/HEAD",
		".git/worktrees/hooks/HEAD",
	}
	for _, p := range allowed {
		if err := mgr.CheckWriteAllowed(p, false); err != nil {
			t.Errorf("mgr.CheckWriteAllowed(%q, false) = %v, want nil", p, err)
		}
	}

	// Allowed when allowShell is true.
	if err := mgr.CheckWriteAllowed(".git/worktrees/wt1/config.worktree", true); err != nil {
		t.Errorf("mgr.CheckWriteAllowed(..., true) = %v, want nil", err)
	}
}
