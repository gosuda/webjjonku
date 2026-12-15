//go:build unix

package skills

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Property: Named pipes (FIFOs) placed as SKILL.md or bundled resources never block
// Discover or ReadFromCatalog; non-regular files are rejected immediately before open(2).
// Fault detected: Blocking root.Open on FIFO before checking Mode().IsRegular().
func TestFIFODoesNotDeadlockDiscoverOrRead(t *testing.T) {
	t.Parallel()

	t.Run("bundled_resource_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		skillDir := writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".agents", "skills"), "pipe-skill",
			"---\nname: pipe-skill\ndescription: skill with fifo resource\n---\nbody\n")
		fifoPath := filepath.Join(skillDir, "trap.pipe")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifoPath, err)
		}

		type outcome struct {
			cat      *Catalog
			fullRes  *ReadResult
			pipeErr  error
			setupErr error
		}
		done := make(chan outcome, 1)
		go func() {
			cat, err := Discover(opts)
			if err != nil {
				done <- outcome{setupErr: err}
				return
			}
			fullRes, err := ReadFromCatalog(cat, "pipe-skill", "", 0, 0)
			if err != nil {
				done <- outcome{setupErr: err}
				return
			}
			_, pipeErr := ReadFromCatalog(cat, "pipe-skill", "trap.pipe", 0, 0)
			done <- outcome{cat: cat, fullRes: fullRes, pipeErr: pipeErr}
		}()

		select {
		case out := <-done:
			if out.setupErr != nil {
				t.Fatalf("unexpected setup error: %v", out.setupErr)
			}
			if slices.Contains(out.fullRes.BundledFiles, "trap.pipe") {
				t.Errorf("FIFO must not appear in BundledFiles: %v", out.fullRes.BundledFiles)
			}
			if !errors.Is(out.pipeErr, ErrInvalidResource) {
				t.Errorf("ReadFromCatalog(trap.pipe) err = %v, want ErrInvalidResource", out.pipeErr)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("ReadFromCatalog deadlocked on FIFO bundled resource")
		}
	})

	t.Run("skill_md_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		fifoSkillDir := filepath.Join(opts.WorkspaceRoot, ".agents", "skills", "fifo-entry")
		if err := os.MkdirAll(fifoSkillDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", fifoSkillDir, err)
		}
		fifoPath := filepath.Join(fifoSkillDir, SkillFilename)
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifoPath, err)
		}

		type outcome struct {
			cat *Catalog
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			cat, err := Discover(opts)
			done <- outcome{cat: cat, err: err}
		}()

		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("Discover: %v", out.err)
			}
			if _, ok := out.cat.Lookup("fifo-entry"); ok {
				t.Fatal("FIFO SKILL.md must not be discovered")
			}
			if len(out.cat.Warnings) == 0 {
				t.Error("expected discovery warning for FIFO SKILL.md")
			}
			for _, w := range out.cat.Warnings {
				if strings.Contains(w, "\u2014") {
					t.Errorf("warning contains em-dash: %q", w)
				}
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Discover deadlocked on FIFO SKILL.md")
		}
	})

	t.Run("repo_skills_dir_fifo", func(t *testing.T) {
		t.Parallel()

		timer := time.NewTimer(time.Second)
		defer timer.Stop()

		for _, relDir := range []string{".webjjonku/skills", ".agents/skills", ".claude/skills"} {
			t.Run(strings.ReplaceAll(relDir, "/", "_"), func(t *testing.T) {
				opts := isolatedOpts(t)
				opts.IncludeClaudeSkills = true
				fifoDir := filepath.Join(opts.WorkspaceRoot, filepath.FromSlash(relDir))
				if err := os.MkdirAll(filepath.Dir(fifoDir), 0o755); err != nil {
					t.Fatalf("mkdir parent of %s: %v", fifoDir, err)
				}
				if err := syscall.Mkfifo(fifoDir, 0o600); err != nil {
					t.Fatalf("mkfifo %s: %v", fifoDir, err)
				}

				type outcome struct {
					cat *Catalog
					err error
				}
				done := make(chan outcome, 1)
				go func() {
					cat, err := Discover(opts)
					done <- outcome{cat: cat, err: err}
				}()

				timer.Reset(time.Second)
				select {
				case out := <-done:
					if out.err != nil {
						t.Fatalf("Discover: %v", out.err)
					}
					if len(out.cat.Warnings) == 0 {
						t.Errorf("expected warning when %s is a FIFO", relDir)
					}
					for _, w := range out.cat.Warnings {
						if strings.Contains(w, "\u2014") {
							t.Errorf("warning contains em-dash: %q", w)
						}
					}
				case <-timer.C:
					t.Fatalf("Discover deadlocked on FIFO repo skills dir %s", relDir)
				}
			})
		}
	})

	t.Run("symlink_to_in_workspace_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		fifoTarget := filepath.Join(opts.WorkspaceRoot, "other.fifo")
		if err := syscall.Mkfifo(fifoTarget, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifoTarget, err)
		}
		repoSkillsDir := filepath.Join(opts.WorkspaceRoot, ".agents", "skills")
		if err := os.MkdirAll(repoSkillsDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", repoSkillsDir, err)
		}
		if err := os.Symlink("../../other.fifo", filepath.Join(repoSkillsDir, "sym-fifo")); err != nil {
			t.Fatalf("symlink sym-fifo: %v", err)
		}

		type outcome struct {
			cat *Catalog
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			cat, err := Discover(opts)
			done <- outcome{cat: cat, err: err}
		}()

		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("Discover: %v", out.err)
			}
			if _, ok := out.cat.Lookup("sym-fifo"); ok {
				t.Fatal("symlink to FIFO must not be discovered as a skill")
			}
			if len(out.cat.Warnings) != 0 {
				t.Errorf("expected non-dir in-workspace symlink to skip silently, got warnings: %v", out.cat.Warnings)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Discover deadlocked on symlink pointing to in-workspace FIFO")
		}
	})

	t.Run("workspace_root_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		wsFIFO := filepath.Join(t.TempDir(), "ws.fifo")
		if err := syscall.Mkfifo(wsFIFO, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", wsFIFO, err)
		}
		opts.WorkspaceRoot = wsFIFO

		type outcome struct {
			cat *Catalog
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			cat, err := Discover(opts)
			done <- outcome{cat: cat, err: err}
		}()

		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("Discover: %v", out.err)
			}
			if len(out.cat.Warnings) == 0 {
				t.Error("expected warning when WorkspaceRoot is a FIFO")
			}
			for _, w := range out.cat.Warnings {
				if strings.Contains(w, "\u2014") {
					t.Errorf("warning contains em-dash: %q", w)
				}
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Discover deadlocked on FIFO WorkspaceRoot")
		}
	})

	t.Run("user_skills_dir_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		userSkillsFIFO := filepath.Join(opts.ConfigDir, "skills")
		if err := syscall.Mkfifo(userSkillsFIFO, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", userSkillsFIFO, err)
		}

		type outcome struct {
			cat *Catalog
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			cat, err := Discover(opts)
			done <- outcome{cat: cat, err: err}
		}()

		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("Discover: %v", out.err)
			}
			if len(out.cat.Warnings) == 0 {
				t.Error("expected warning when user skills root is a FIFO")
			}
			for _, w := range out.cat.Warnings {
				if strings.Contains(w, "\u2014") {
					t.Errorf("warning contains em-dash: %q", w)
				}
			}
		case <-time.After(1 * time.Second):
			t.Fatal("Discover deadlocked on FIFO user skills dir")
		}
	})

	t.Run("toctou_repo_skill_dir_swapped_to_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		skillDir := writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".agents", "skills"), "swap-repo",
			"---\nname: swap-repo\ndescription: repo skill swapped to fifo\n---\nbody\n")
		cat, err := Discover(opts)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if err := os.RemoveAll(skillDir); err != nil {
			t.Fatalf("remove %s: %v", skillDir, err)
		}
		if err := syscall.Mkfifo(skillDir, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", skillDir, err)
		}

		done := make(chan error, 1)
		go func() {
			_, readErr := ReadFromCatalog(cat, "swap-repo", "", 0, 0)
			done <- readErr
		}()

		select {
		case readErr := <-done:
			if readErr == nil {
				t.Fatal("ReadFromCatalog must fail when repo skill dir is swapped to a FIFO")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("ReadFromCatalog deadlocked on repo skill dir TOCTOU-swapped to FIFO")
		}
	})

	t.Run("toctou_user_skill_dir_swapped_to_fifo", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		skillDir := writeSkillFile(t, filepath.Join(opts.HomeDir, ".agents", "skills"), "swap-user",
			"---\nname: swap-user\ndescription: user skill swapped to fifo\n---\nbody\n")
		cat, err := Discover(opts)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if err := os.RemoveAll(skillDir); err != nil {
			t.Fatalf("remove %s: %v", skillDir, err)
		}
		if err := syscall.Mkfifo(skillDir, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", skillDir, err)
		}

		done := make(chan error, 1)
		go func() {
			_, readErr := ReadFromCatalog(cat, "swap-user", "", 0, 0)
			done <- readErr
		}()

		select {
		case readErr := <-done:
			if readErr == nil {
				t.Fatal("ReadFromCatalog must fail when user skill dir is swapped to a FIFO")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("ReadFromCatalog deadlocked on user skill dir TOCTOU-swapped to FIFO")
		}
	})
}
