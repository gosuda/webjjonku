package mcpserver

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/workspace"
)

func TestSecondaryMountIndependentOfConfigUpdate(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Roots = []string{t.TempDir()}
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	active := rt.ActiveRoot()
	other := t.TempDir()
	ctx := t.Context()
	complete := make(chan error, 1)
	var mounts sync.WaitGroup
	defer mounts.Wait()
	_, err = rt.UpdateConfig(func(*config.Config) error {
		mounts.Go(func() {
			if _, err := rt.AttachMount(ctx, workspace.Mount{Root: filepath.Join(other, "missing")}); err == nil {
				complete <- errors.New("accepted missing mount")
				return
			}
			attached, err := rt.AttachMount(ctx, workspace.Mount{Root: other})
			if err == nil {
				err = rt.DetachMount(ctx, attached.ID)
			}
			complete <- err
		})
		select {
		case err := <-complete:
			return err
		case <-time.After(2 * time.Second):
			return errors.New("secondary mount validation waited for an unrelated config update")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.ActiveRoot() != active || len(rt.Workspace().Mounts()) != 1 {
		t.Fatalf("secondary mount affected the primary root: %v", rt.Workspace().Mounts())
	}
}

func TestMountReconnectPublishesDefaultWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := config.Default()
	cfg.Roots = []string{t.TempDir()}
	rt, err := NewRuntime(t.Context(), RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	old := rt.Workspace().Mounts()[0]
	dir := filepath.Join(old.Root, ".agents", "skills", "reconnect")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const skill = "---\nname: reconnect\ndescription: only in the mounted project\n---\nproject instructions\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skill), 0o600); err != nil {
		t.Fatal(err)
	}
	checkDefaultMount(t, rt, old.Root)
	initial := rt.Search()
	var events []string
	rt.SetOnSSEEvent(func(kind string, payload any) {
		if kind != "workspace" {
			return
		}
		data, _ := payload.(map[string]any)
		root, ok := data["root"].(string)
		if !ok {
			t.Fatalf("workspace notification without root: %v", payload)
		}
		events = append(events, root)
		checkDefaultMount(t, rt, root)
		if root == old.Root && len(events) == 2 {
			bound := rt.Search()
			checkSecondaryMount(t, rt)
			if rt.Search() != bound {
				t.Error("invalid or secondary mount refreshed the default search engine")
			}
		}
	})
	if err := rt.DetachMount(t.Context(), old.ID); err != nil {
		t.Fatal(err)
	}
	checkDefaultMount(t, rt, "")
	unbound := rt.Search()
	if unbound == initial {
		t.Error("final detach kept the previous search engine")
	}
	if _, err := rt.AttachMount(t.Context(), workspace.Mount{Root: old.Root}); err != nil {
		t.Fatal(err)
	}
	checkDefaultMount(t, rt, old.Root)
	if rt.Search() == unbound {
		t.Error("reconnect kept the unbound search engine")
	}
	if !slices.Equal(events, []string{"", old.Root}) {
		t.Fatalf("workspace events = %q, want final detach and reconnect only", events)
	}
}

func checkDefaultMount(t *testing.T, rt *Runtime, root string) {
	t.Helper()
	if rt.ActiveRoot() != root || rt.ActiveRootFor("c_000000000001") != root {
		t.Fatalf("active = %q, chat = %q, want %q", rt.ActiveRoot(), rt.ActiveRootFor("c_000000000001"), root)
	}
	catalog, err := rt.Skills().List("")
	if err != nil {
		t.Fatal(err)
	}
	if _, found := catalog.Lookup("reconnect"); found != (root != "") {
		t.Fatalf("default project skill present = %t for root %q", found, root)
	}
}

func checkSecondaryMount(t *testing.T, rt *Runtime) {
	t.Helper()
	if _, err := rt.AttachMount(t.Context(), workspace.Mount{}); !errors.Is(err, workspace.ErrEmptyPath) {
		t.Fatalf("empty mount: %v", err)
	}
	other, err := rt.AttachMount(t.Context(), workspace.Mount{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.DetachMount(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
}
