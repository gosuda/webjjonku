package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

	// ResolvePathInWorkspace targets a specific alias explicitly.
	resA, err := mgr.ResolvePathInWorkspace("api", "server.go")
	if err != nil {
		t.Fatalf("ResolvePathInWorkspace(api, server.go): %v", err)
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
