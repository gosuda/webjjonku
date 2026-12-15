package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/chatctx"
)

func TestTouchChatRootRefreshesCachedDefault(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager([]string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	const chat = "c_000000000000"
	mgr.RestoreActiveRootFor(chat, "")
	for i := range MaxChatSessions - 1 {
		mgr.RestoreActiveRootFor("c_"+strconv.Itoa(100000000000+i), "")
	}
	if !mgr.RefreshCachedChatRoot(chat) {
		t.Fatal("a chat with no persisted selection should cache the default")
	}
	mgr.RestoreActiveRootFor("c_000000000001", "")
	if !mgr.RefreshCachedChatRoot(chat) || mgr.RefreshCachedChatRoot("c_100000000000") {
		t.Fatal("cache overflow should evict the oldest untouched chat")
	}
}

func TestRestoreActiveRootForKeepsNewerLiveSelection(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager([]string{t.TempDir(), t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	const chat = "c_000000000001"
	roots := mgr.Roots()
	if _, err := mgr.SetActiveRootFor(t.Context(), chat, roots[1], false); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []bool{true, false} {
		mgr.RestoreActiveRootFor(chat, roots[0])
		if got := mgr.ActiveRootFor(chat); got != roots[1] || mgr.WorkspaceChangedFor(chat) != changed {
			t.Fatalf("late restore: root = %q, changed=%v; want %q, changed=%v", got, mgr.WorkspaceChangedFor(chat), roots[1], changed)
		}
		mgr.AckWorkspaceChangedFor(chat)
	}
}

func TestLateRestoreCannotReplaceNewerDetachedSelection(t *testing.T) {
	t.Parallel()
	m, err := NewManager([]string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	const chat = "c_000000000009"
	fallback := m.ActiveRoot()
	attach := func(dir string) Mount {
		t.Helper()
		mt, err := m.AttachMount(Mount{Root: dir})
		if err != nil {
			t.Fatal(err)
		}
		return mt
	}
	selectThenDetach := func(mt Mount) {
		t.Helper()
		if _, err := m.SetActiveRootFor(t.Context(), chat, mt.Root, false); err != nil {
			t.Fatal(err)
		}
		if err := m.DetachMount(mt.ID); err != nil {
			t.Fatal(err)
		}
	}
	older := attach(t.TempDir())
	selectThenDetach(older)
	attach(older.Root)
	newer := attach(t.TempDir())
	selectThenDetach(newer)
	m.AckWorkspaceChangedFor(chat)
	m.RestoreActiveRootFor(chat, older.Root)
	if got := m.ActiveRootFor(chat); got != fallback {
		t.Errorf("late restoration replaced the fallback with %q", got)
	}
	attach(newer.Root)
	m.RefreshCachedChatRoot(chat)
	if got := m.ActiveRootFor(chat); got != newer.Root || !m.WorkspaceChangedFor(chat) {
		t.Fatalf("want the newer project and a change notice; got %q, changed=%t", got, m.WorkspaceChangedFor(chat))
	}
}

func TestGeneratedMountIDDoesNotReplaceLiveMount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id string }{
		{"generated", ""},
		{"explicit", "mount-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr, err := NewManager([]string{t.TempDir()}, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mgr.Close() }()
			static := mgr.ActiveRoot()
			attach := func(id, alias string) Mount {
				t.Helper()
				mt, err := mgr.AttachMount(Mount{ID: id, Alias: alias, Root: t.TempDir(), Env: []string{"PROJECT=" + alias}})
				if err != nil {
					t.Fatal(err)
				}
				return mt
			}
			a := attach("", "a")
			b := attach(tc.id, "b")
			if tc.id != "" && b.ID != tc.id {
				t.Fatalf("explicit ID = %q, want %q", b.ID, tc.id)
			}
			if err := mgr.DetachMount(a.ID); err != nil {
				t.Fatal(err)
			}
			c := attach("", "c")
			check := func(mt Mount) {
				t.Helper()
				res, err := mgr.ResolvePathInWorkspaceFor(chatctx.DefaultID, mt.Alias, ".")
				if err != nil || res.AbsPath != mt.Root {
					t.Fatalf("resolve %q after mount churn = %q, %v; want %q", mt.Alias, res.AbsPath, err, mt.Root)
				}
				if env := mgr.EnvForPath(res.AbsPath); len(env) != 1 || env[0] != "PROJECT="+mt.Alias {
					t.Fatalf("environment for %q = %v", mt.Alias, env)
				}
			}
			check(b)
			if err := mgr.DetachMount(b.ID); err != nil {
				t.Fatal(err)
			}
			check(c)
			if got, err := mgr.RootForWorkspaceHintFor(chatctx.DefaultID, static, ""); err != nil || got != static {
				t.Fatalf("static root after detach = %q, %v; want %q", got, err, static)
			}
		})
	}
}

func TestExplicitMountReplacementReleasesOnlyUnusedRoots(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager([]string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	attach := func(root string) Mount {
		t.Helper()
		mt, err := mgr.AttachMount(Mount{ID: "editor", Alias: "project", Root: root})
		if err != nil {
			t.Fatal(err)
		}
		return mt
	}
	static := mgr.ActiveRoot()
	attach(static)
	old := attach(t.TempDir())
	if _, err := mgr.OpenRoot(static); err != nil {
		t.Fatalf("replacing a shared mount dropped its static root: %v", err)
	}
	handle, err := mgr.OpenRoot(old.Root)
	if err != nil {
		t.Fatal(err)
	}
	const chat = "c_0123456789ab"
	if !mgr.RestoreActiveRootFor(chat, old.Root) {
		t.Fatal("could not select the original mount")
	}
	current := attach(t.TempDir())
	if got, err := mgr.RootForWorkspaceHintFor(chatctx.DefaultID, old.Alias, ""); err != nil || got != current.Root {
		t.Fatalf("replacement alias = %q, %v; want %q", got, err, current.Root)
	}
	if _, err := mgr.OpenRoot(old.Root); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("opening replaced root: got %v, want ErrOutsideWorkspace", err)
	}
	if _, err := handle.Stat("."); err == nil {
		t.Fatal("handle for the replaced root is still usable")
	}
	if got := mgr.ActiveRootFor(chat); got != static || !mgr.WorkspaceChangedFor(chat) {
		t.Fatalf("chat after replacement = %q, changed=%v; want %q, changed=true", got, mgr.WorkspaceChangedFor(chat), static)
	}
}

func TestMountsAliasRoutingEnvIsolationAndDotGitGuard(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	dirA := filepath.Join(base, "api")
	dirB := filepath.Join(base, "web")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dirA, "server.go"), []byte("package api\n"), 0o644); err != nil {
		t.Fatalf("write api file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "index.ts"), []byte("export const ok = true;\n"), 0o644); err != nil {
		t.Fatalf("write web file: %v", err)
	}

	mgr, err := NewManager(nil, "")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	mA, err := mgr.AttachMount(Mount{
		Alias:    "api",
		Root:     dirA,
		Env:      []string{"CUSTOM_MOUNT=api", "AWS_PROFILE=work-api"},
		GitName:  "Work User",
		GitEmail: "user@company.com",
	})
	if err != nil {
		t.Fatalf("AttachMount api: %v", err)
	}
	mB, err := mgr.AttachMount(Mount{
		Alias:    "web",
		Root:     dirB,
		Env:      []string{"CUSTOM_MOUNT=web", "AWS_PROFILE=work-web"},
		GitName:  "Work User",
		GitEmail: "user@company.com",
	})
	if err != nil {
		t.Fatalf("AttachMount web: %v", err)
	}

	// Alias-prefix resolution routes to the matching mount without changing ActiveRoot.
	resB, err := mgr.ResolvePath("web/index.ts")
	if err != nil {
		t.Fatalf("ResolvePath(web/index.ts): %v", err)
	}
	if resB.Root != dirB || resB.RelPath != "index.ts" {
		t.Fatalf("got root=%q rel=%q, want root=%q rel=index.ts", resB.Root, resB.RelPath, dirB)
	}

	resA, err := mgr.ResolvePathInWorkspaceFor(chatctx.DefaultID, "api", "server.go")
	if err != nil {
		t.Fatalf("ResolvePathInWorkspaceFor(api, server.go): %v", err)
	}
	if resA.Root != dirA || resA.RelPath != "server.go" {
		t.Fatalf("got root=%q rel=%q, want root=%q rel=server.go", resA.Root, resA.RelPath, dirA)
	}

	// EnvForPath returns isolated env copies per mount directory.
	envA := strings.Join(mgr.EnvForPath(filepath.Join(dirA, "server.go")), "\n")
	envB := strings.Join(mgr.EnvForPath(filepath.Join(dirB, "index.ts")), "\n")
	if !strings.Contains(envA, "CUSTOM_MOUNT=api") || strings.Contains(envA, "CUSTOM_MOUNT=web") {
		t.Fatalf("unexpected envA: %s", envA)
	}
	if !strings.Contains(envB, "CUSTOM_MOUNT=web") || strings.Contains(envB, "CUSTOM_MOUNT=api") {
		t.Fatalf("unexpected envB: %s", envB)
	}

	// Mounts() snapshot never exposes raw Env secrets.
	mounts := mgr.Mounts()
	if len(mounts) != 2 {
		t.Fatalf("len(Mounts) = %d, want 2", len(mounts))
	}
	for _, mt := range mounts {
		if len(mt.Env) != 0 {
			t.Fatalf("Mounts() leaked raw Env for mount %q", mt.Alias)
		}
	}

	// Detaching mount A leaves mount B active and clears mount A env.
	if err := mgr.DetachMount(mA.ID); err != nil {
		t.Fatalf("DetachMount(api): %v", err)
	}
	if got := mgr.EnvForPath(dirA); len(got) != 0 {
		t.Fatalf("expected nil env after DetachMount, got %v", got)
	}
	if got := mgr.ActiveRoot(); got != dirB {
		t.Fatalf("ActiveRoot after detaching api = %q, want %q", got, dirB)
	}
	if err := mgr.DetachMount(mB.ID); err != nil {
		t.Fatalf("DetachMount(web): %v", err)
	}

	// P0: CheckWriteAllowed must reject writing ".git" itself when allowShell is false.
	if err := mgr.CheckWriteAllowed(".git", false); !errors.Is(err, ErrWriteDenied) {
		t.Fatalf("CheckWriteAllowed(.git, false) = %v, want ErrWriteDenied", err)
	}
	if err := mgr.CheckWriteAllowed(".git/hooks/pre-commit", false); !errors.Is(err, ErrWriteDenied) {
		t.Fatalf("CheckWriteAllowed(.git/hooks/pre-commit, false) = %v, want ErrWriteDenied", err)
	}
}
