package workspace

import (
	"errors"
	"testing"
)

func TestMountReconnectReportsChangeAfterLastDetachDuringValidation(t *testing.T) {
	t.Parallel()
	m, err := NewManager([]string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	old := m.Mounts()[0]
	reconnected, change, err := m.attachMount(Mount{Root: old.Root}, func(raw string) (string, error) {
		canon, err := m.validateExistingDir(raw)
		if err != nil {
			return "", err
		}
		detach, err := m.DetachMountWithChange(old.ID)
		if err != nil {
			return "", err
		}
		if detach != (MountChange{Before: old.Root}) || m.ActiveRoot() != "" {
			t.Fatalf("final detach = %+v, active = %q", detach, m.ActiveRoot())
		}
		return canon, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if change != (MountChange{After: old.Root}) || m.ActiveRoot() != old.Root || reconnected.Root != old.Root {
		t.Fatalf("reconnect = %+v, change = %+v, active = %q", reconnected, change, m.ActiveRoot())
	}
}

func TestMountValidationDoesNotClaimConcurrentFirstAttach(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"secondary", "invalid"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, err := NewManager(nil, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = m.Close() }()
			root := t.TempDir()
			var wantErr error
			if name == "invalid" {
				root, wantErr = "", ErrEmptyPath
			}
			var primary string
			_, change, err := m.attachMount(Mount{Root: root}, func(raw string) (string, error) {
				canon, validationErr := m.validateExistingDir(raw)
				attached, first, err := m.AttachMountWithChange(Mount{Root: t.TempDir()})
				primary = attached.Root
				if err != nil || first != (MountChange{After: primary}) {
					t.Fatalf("first attach = %+v, %v", first, err)
				}
				return canon, validationErr
			})
			if !errors.Is(err, wantErr) || change.Before != change.After || m.ActiveRoot() != primary {
				t.Fatalf("%s attach = %+v, %v; active = %q, want %q", name, change, err, m.ActiveRoot(), primary)
			}
		})
	}
}

func TestMountReplacementReportsSelectedFallbackNotReplacement(t *testing.T) {
	t.Parallel()
	m, err := NewManager([]string{t.TempDir(), t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	mounts := m.Mounts()
	old, fallback := mounts[0], mounts[1]
	replacement, change, err := m.AttachMountWithChange(Mount{ID: old.ID, Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if change != (MountChange{Before: old.Root, After: fallback.Root}) || m.ActiveRoot() != fallback.Root {
		t.Fatalf("replacement selected %+v, active = %q, want %q", change, m.ActiveRoot(), fallback.Root)
	}
	change, err = m.DetachMountWithChange(fallback.ID)
	if err != nil || change != (MountChange{Before: fallback.Root, After: replacement.Root}) {
		t.Fatalf("detach selected %+v, %v; want %q", change, err, replacement.Root)
	}
}
