package control_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/settings"
)

// A path such as "." leads to another folder in each program. A program that starts from
// an icon works in the personal folder or in the root of the disk, and must not open that.
func TestAFolderWithoutAFullPathIsNeverOpened(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	folder := realDir(t)
	cfg := onDisk(t, dir)
	cfg.Roots, cfg.ActiveRoot = []string{".", folder}, "."
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAutoStart(t.Context(), profile, true); err != nil {
		t.Fatal(err)
	}
	nothingOpen := func() {
		t.Helper()
		if st, err := hub.QueryStatus(t.Context(), dir); err == nil {
			t.Fatalf("open: %+v", st.Mounts)
		}
	}

	e := wantCode(t, s.StartHub(t.Context(), profile), api.CodeFolderMissing)
	if e.Field != settings.Roots || !strings.Contains(e.Message, `"." is not a full path`) {
		t.Fatalf("error = %+v", e)
	}
	nothingOpen()
	s.StartChosen(t.Context())
	nothingOpen()
	st := state(t, s)
	if st.StartProblem == nil || st.StartProblem.Code != api.CodeFolderMissing {
		t.Fatalf("problem = %v", st.StartProblem)
	}
	if f := find(t, st.Folders, "."); !f.Missing || f.Saved != "." || f.GitEmail != "" {
		t.Fatalf("folder = %+v", f)
	}

	save(t, s, map[string]any{"roots": []string{folder}})
	if cfg := onDisk(t, dir); cfg.ActiveRoot != "" || !slices.Equal(cfg.Roots, []string{folder}) {
		t.Fatalf("saved: %q, main folder %q", cfg.Roots, cfg.ActiveRoot)
	}
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	if folders := state(t, s).Folders; len(folders) != 1 || folders[0].Path != folder || folders[0].MountID == "" {
		t.Fatalf("folders = %+v", folders)
	}
	for range 2 { // running, then offline
		_, err := s.Save(t.Context(), profile, vals(t, map[string]any{"roots": []string{folder, "."}}), nil)
		if e := wantCode(t, err, api.CodeFolderMissing); e.Field != settings.Roots {
			t.Fatalf("field = %q", e.Field)
		}
		if got := onDisk(t, dir).Roots; !slices.Equal(got, []string{folder}) {
			t.Fatalf("saved: %q", got)
		}
		if err := s.StopHub(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAMainFolderWithoutAFullPathIsNeverUsed(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := onDisk(t, dir)
	cfg.Roots, cfg.ActiveRoot = []string{here}, "."
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	e := wantCode(t, s.StartHub(t.Context(), profile), api.CodeMainFolder)
	if e.Field != settings.ActiveRoot || !strings.Contains(e.Message, `"." is not a full path`) {
		t.Fatalf("error = %+v", e)
	}
}

// webjjonku runs a command of the CLI in folder.
func webjjonku(t *testing.T, folder, dir string, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, append(args, "--config-dir", dir)...)
	cmd.Dir = folder
	cmd.Env = append(os.Environ(), "WEBJJONKU_KEY=", "WEBJJONKU_PROFILE=")
	return cmd
}

// The help of serve has the example "--root .", and a config command then saves the dot.
func TestTheDotOfAStartCommandStaysHarmless(t *testing.T) {
	t.Parallel()
	s, dir := newService(t, nil)
	project := realDir(t)
	run := webjjonku(t, project, dir, "serve", "--root", ".")
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Process.Kill(); _ = run.Wait() })
	for limit := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if _, err := hub.QueryStatus(t.Context(), dir); err == nil {
			break
		} else if time.Now().After(limit) {
			t.Fatal(err)
		}
	}
	if out, err := webjjonku(t, project, dir, "config", "snap-mode", "file_only").CombinedOutput(); err != nil {
		t.Fatalf("config: %v\n%s", err, out)
	}
	if got := onDisk(t, dir).Roots; !slices.Equal(got, []string{"."}) {
		t.Fatalf("saved: %q", got)
	}

	folders := state(t, s).Folders
	if f := find(t, folders, project); len(folders) != 2 || f.Source != api.SourceRun || f.Saved != "" {
		t.Fatalf("folders = %+v", folders)
	}
	if f := find(t, folders, "."); !f.Missing || f.MountID != "" {
		t.Fatalf("folder = %+v", f)
	}
	wantCode(t, s.RestartHub(t.Context(), profile, nil), api.CodeFolderMissing)
	if st, err := hub.QueryStatus(t.Context(), dir); err != nil || st.PID != run.Process.Pid {
		t.Fatalf("the refused restart changed the Hub: %+v, %v", st, err)
	}
	save(t, s, map[string]any{"roots": []string{".", project}}) // "Always open"
	save(t, s, map[string]any{"roots": []string{project}})      // "Take off the list" of the dot
	if cfg := onDisk(t, dir); cfg.ActiveRoot != "" || !slices.Equal(cfg.Roots, []string{project}) {
		t.Fatalf("saved: %q, main folder %q", cfg.Roots, cfg.ActiveRoot)
	}
	folders = state(t, s).Folders
	if len(folders) != 1 || folders[0].MountID == "" || folders[0].Source != api.SourceSaved {
		t.Fatalf("folders = %+v", folders)
	}
}
