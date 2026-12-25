package hub_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
)

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func saveFolders(t *testing.T, dir, main string, folders ...string) map[string]any {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"settings": map[string]any{"roots": append([]string{}, folders...), "activeRoot": main}})
	if err != nil {
		t.Fatal(err)
	}
	return ask(t, dir, hub.ActionConfigPatch, string(patch))
}

func openFolders(t *testing.T, dir string) []string {
	t.Helper()
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, m := range st.Mounts {
		open = append(open, m.Root)
	}
	slices.Sort(open)
	return open
}

func sorted(folders ...string) []string {
	slices.Sort(folders)
	return folders
}

func TestSavedFoldersOpenAndCloseWithoutARestart(t *testing.T) {
	t.Parallel()
	a, b, c, run := realDir(t), realDir(t), realDir(t), realDir(t)
	h, dir := startHubIn(t, func(cfg *config.Config) { cfg.Roots = []string{run} })
	saved := config.Default()
	saved.Roots = []string{a}
	if err := config.SaveAtomic(dir, saved); err != nil {
		t.Fatal(err)
	}

	// The folder of this run stays, and a saved one that this run left out stays closed.
	if got := saveFolders(t, dir, "", a, b, c); got["type"] != hub.MsgTypeOK {
		t.Fatalf("%v", got["error"])
	}
	if got, want := openFolders(t, dir), sorted(b, c, run); !slices.Equal(got, want) {
		t.Fatalf("open: %q, want %q", got, want)
	}
	saveFolders(t, dir, c, a, c)
	if got, want := openFolders(t, dir), sorted(c, run); !slices.Equal(got, want) {
		t.Fatalf("open: %q, want %q", got, want)
	}
	if got := h.Runtime().ActiveRoot(); got != c {
		t.Fatalf("main folder %q, want %q", got, c)
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil || len(st.RestartPending) != 0 {
		t.Fatalf("pending = %v, err = %v", st.RestartPending, err)
	}
}

func TestAFolderThatCannotOpenChangesNothing(t *testing.T) {
	t.Parallel()
	a, b := realDir(t), realDir(t)
	_, dir := startHubIn(t, nil)
	saveFolders(t, dir, "", a)
	terminal, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: a})
	if err != nil {
		t.Fatal(err)
	}
	if got := saveFolders(t, dir, "", a, b, filepath.Join(b, "missing")); got["type"] != hub.MsgTypeError {
		t.Fatal("a folder that does not exist was saved")
	}
	_ = terminal.Close()
	for ev := range terminal.Events {
		if ev.Workspace == b {
			t.Errorf("the terminal reads %q, and this folder never was there", ev.Summary)
		}
	}
	waitFor(t, func() bool { return len(openFolders(t, dir)) == 1 })
	if got := openFolders(t, dir); !slices.Equal(got, []string{a}) {
		t.Fatalf("open: %q", got)
	}
	if cfg, err := config.Load(dir); err != nil || !slices.Equal(cfg.Roots, []string{a}) {
		t.Fatalf("saved: %q, err = %v", cfg.Roots, err)
	}
}

// `webjjonku up` starts a Hub that stops after its last terminal. A person who saves a
// folder there expects it to stay open.
func TestAHubWithANewSavedFolderKeepsRunning(t *testing.T) {
	t.Parallel()
	const idle = 100 * time.Millisecond
	for _, tc := range []struct {
		name string
		save bool
	}{{"a folder is saved", true}, {"nothing is saved", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, attached, saved := t.TempDir(), realDir(t), realDir(t)
			cfg := config.Default()
			cfg.Port, cfg.KeepAwake = 0, false
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, IdleTimeout: idle})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			stopped := make(chan error, 1)
			go func() { stopped <- h.Wait() }()
			sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: attached})
			if err != nil {
				t.Fatal(err)
			}
			if tc.save {
				saveFolders(t, dir, "", saved)
			}
			if err := sess.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stopped:
				if tc.save {
					t.Fatal("the Hub stopped, and the saved folder closed with it")
				}
				return
			case <-time.After(10 * idle):
			}
			if !tc.save {
				t.Fatal("the Hub did not stop after its last terminal")
			}
			if got := openFolders(t, dir); !slices.Equal(got, []string{saved}) {
				t.Fatalf("open: %q", got)
			}
		})
	}
}

// A terminal ends, or a person closes the control panel. The chats in a folder that was
// saved in the meantime go on there, and a folder that is not saved closes.
func TestASavedFolderOutlivesItsTerminals(t *testing.T) {
	t.Parallel()
	const chatID = "chat"
	for _, tc := range []struct {
		name    string
		leftOut bool // the folder is on the list, but the start command chose other ones
		saves   func(save func(folders ...string), work string)
		stays   bool
	}{
		{"saved", false, func(save func(...string), work string) { save(work) }, true},
		{"saved and undone", false, func(save func(...string), work string) { save(work); save() }, false},
		{"not saved", false, func(func(...string), string) {}, false},
		{"left out of this run", true, func(func(...string), string) {}, false},
		{"left out of this run and saved again", true, func(save func(...string), work string) { save(); save(work) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, work := realDir(t), realDir(t)
			h, dir := startHubIn(t, func(cfg *config.Config) { cfg.Roots = []string{first} })
			if tc.leftOut {
				disk := config.Default()
				disk.Roots = []string{work}
				if err := config.SaveAtomic(dir, disk); err != nil {
					t.Fatal(err)
				}
			}
			var terminals []*hub.AttachSession
			for range 2 {
				sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: work, Alias: "shop", Env: []string{"TOKEN=x"}, GitEmail: "a@example.com"})
				if err != nil {
					t.Fatal(err)
				}
				terminals = append(terminals, sess)
			}
			ws := h.Runtime().Workspace()
			if _, err := ws.SetActiveRootFor(t.Context(), chatID, work, false); err != nil {
				t.Fatal(err)
			}
			tc.saves(func(folders ...string) { saveFolders(t, dir, "", folders...) }, work)
			for left := 1; left >= 0; left-- { // the entries of the terminals that go on
				if n := len(ws.Mounts()); n != left+2 {
					t.Fatalf("%d entries, want %d", n, left+2)
				}
				if err := terminals[left].Close(); err != nil {
					t.Fatal(err)
				}
				entries := left + 1
				if left == 0 && tc.stays {
					entries++
				}
				waitFor(t, func() bool { return len(ws.Mounts()) == entries && len(ws.EnvForPath(work)) == left })
			}
			if got := ws.ActiveRootFor(chatID); (got == work) != tc.stays {
				t.Fatalf("the chat works in %q", got)
			}
			if !tc.stays {
				return
			}
			if m := ws.Mounts()[1]; m.Alias != "shop" || !hub.IsSavedMount(m) || m.GitEmail != "" {
				t.Fatalf("the entry of the folder changed: %+v", m)
			}
			saveFolders(t, dir, "")
			if got := openFolders(t, dir); !slices.Equal(got, []string{first}) {
				t.Fatalf("open: %q", got)
			}
		})
	}
}

// A saved link can lead to another folder after the Hub opened it. The folder that the entry
// opened closes with it, unless another entry keeps that folder.
func TestAnEntryClosesTheFolderThatItOpened(t *testing.T) {
	t.Parallel()
	const before, during, terminal = "saved before the start", "saved during the run", "open in a terminal before"
	for _, how := range []string{before, during, terminal} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			folder, other, link := realDir(t), realDir(t), filepath.Join(realDir(t), "link")
			lead := func(target string) {
				_ = os.Remove(link)
				if err := os.Symlink(target, link); err != nil {
					t.Skip(err)
				}
			}
			lead(folder)
			dir, cfg := t.TempDir(), config.Default()
			if how == before {
				cfg.Roots = []string{link}
			}
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			cfg.Port, cfg.KeepAwake = 0, false
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			var sess *hub.AttachSession
			if how == terminal {
				if sess, err = hub.Attach(t.Context(), dir, hub.AttachRequest{Root: folder}); err != nil {
					t.Fatal(err)
				}
			}
			saveFolders(t, dir, "", link)

			lead(other)
			if sess != nil {
				_ = sess.Close()
				waitFor(t, func() bool {
					mounts := h.Runtime().Workspace().Mounts()
					return len(mounts) != 1 || hub.IsSavedMount(mounts[0])
				})
			}
			for _, step := range []struct{ saved, open []string }{
				{[]string{link, folder}, []string{folder}},
				{[]string{folder}, []string{folder}},
				{nil, nil},
				{[]string{link}, []string{other}},
			} {
				saveFolders(t, dir, "", step.saved...)
				if got := openFolders(t, dir); !slices.Equal(got, step.open) {
					t.Fatalf("saved %q, open %q, want %q", step.saved, got, step.open)
				}
			}

			lead(folder)
			saveFolders(t, dir, "")
			if got := openFolders(t, dir); len(got) != 0 {
				t.Fatalf("open after the entry left the list: %q", got)
			}
		})
	}
}

// The saved folder itself can become a link too, even to another folder on the list.
func TestAFolderThatBecameALinkClosesWithItsEntry(t *testing.T) {
	t.Parallel()
	folder, other := realDir(t), realDir(t)
	h, dir := startHubIn(t, nil)
	saveFolders(t, dir, "", folder, other)
	if err := os.Rename(folder, folder+"-moved"); err != nil {
		t.Skip(err) // Windows moves no folder that is open
	}
	if err := os.Symlink(other, folder); err != nil {
		t.Skip(err)
	}
	saveFolders(t, dir, "", other)
	if mounts := h.Runtime().Workspace().Mounts(); len(mounts) != 1 || mounts[0].Root != other {
		t.Fatalf("open: %+v", mounts)
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it did not happen in time")
		}
	}
}

// The start command opened this folder, so the list for the next start does not close it.
func TestAFolderOfTheStartCommandStaysOpen(t *testing.T) {
	t.Parallel()
	saved, run := realDir(t), realDir(t)
	dir := t.TempDir()
	disk := config.Default()
	disk.Roots = []string{saved}
	if err := config.SaveAtomic(dir, disk); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Roots = 0, false, []string{saved, run}
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	saveFolders(t, dir, "", saved, run)
	saveFolders(t, dir, "", saved)
	if got, want := openFolders(t, dir), sorted(saved, run); !slices.Equal(got, want) {
		t.Fatalf("open: %q, want %q", got, want)
	}
	saveFolders(t, dir, "")
	if got := openFolders(t, dir); !slices.Equal(got, []string{run}) {
		t.Fatalf("open: %q, want only the folder of the start command", got)
	}
}

// The start command can also name it with a short path.
func TestTheDotOfTheStartCommandStaysOpen(t *testing.T) {
	project := realDir(t)
	t.Chdir(project)
	_, dir := startHubIn(t, func(cfg *config.Config) { cfg.Roots = []string{"."} })
	saveFolders(t, dir, "", project)
	saveFolders(t, dir, "")
	if got := openFolders(t, dir); !slices.Equal(got, []string{project}) {
		t.Fatalf("open: %q, want the folder of the start command", got)
	}
}

// chat connects an app that names no folder, so it works in the main folder of the Hub.
func chat(t *testing.T, dir string) func(folder string) {
	t.Helper()
	status := ask(t, dir, hub.ActionStatus, "null")["status"].(map[string]any)
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: status["magicUrl"].(string)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return func(folder string) {
		t.Helper()
		for file, call := range map[string]*mcp.CallToolParams{
			"written.txt": {Name: "write_file", Arguments: map[string]any{"path": "written.txt", "content": "x"}},
			"made.txt":    {Name: "exec_command", Arguments: map[string]any{"cmd": "echo x> made.txt"}},
		} {
			res, err := session.CallTool(t.Context(), call)
			if err != nil || res.IsError {
				t.Fatalf("%s: %v %+v", call.Name, err, res)
			}
			if err := os.Remove(filepath.Join(folder, file)); errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s worked in another folder than %s", call.Name, folder)
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A chat works in the project of a terminal or of --root while a person saves another
// project. Its next command must not run in that one.
func TestASaveLeavesARunningChatInItsFolder(t *testing.T) {
	t.Parallel()
	for name, open := range map[string]func(t *testing.T, work string) string{
		"terminal": func(t *testing.T, work string) string {
			dir := startIdleHub(t, nil)
			sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: work})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			return dir
		},
		"start command": func(t *testing.T, work string) string {
			return startIdleHub(t, func(cfg *config.Config) { cfg.Roots = []string{work} })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			work, other := realDir(t), realDir(t)
			dir := open(t, work)
			worksIn := chat(t, dir)
			worksIn(work)
			saveFolders(t, dir, "", other)
			worksIn(work)
			saveFolders(t, dir, "") // Undo
			worksIn(work)
			saveFolders(t, dir, "", other)
			saveFolders(t, dir, other, other) // the person chooses the main folder
			worksIn(other)
		})
	}
}

func TestWhenTheMainFolderFollowsASave(t *testing.T) {
	t.Parallel()
	a, b, c, run := realDir(t), realDir(t), realDir(t), realDir(t)
	for _, tc := range []struct {
		name     string
		run      []string // the folders of the start command, or the saved ones if empty
		terminal string   // a folder that a terminal has open
		saves    func(save func(main string, folders ...string))
		want     string
	}{
		{"it is cleared", nil, "", func(save func(string, ...string)) { save("", a, b) }, a},
		{"it is removed", nil, "", func(save func(string, ...string)) { save("", a) }, a},
		{"it is removed and comes back", nil, "", func(save func(string, ...string)) { save("", a); save(b, a, b) }, b},
		{"it is removed but a terminal has it open", nil, b, func(save func(string, ...string)) { save("", a) }, b},
		{"another one is in use and it is cleared", []string{run}, "", func(save func(string, ...string)) { save("", a, b) }, run},
		{"another one is in use and it comes back", []string{run}, "", func(save func(string, ...string)) { save("", a); save(b, a, b) }, run},
		{"another one is in use and a folder is added", []string{run, b}, "", func(save func(string, ...string)) { save(b, a, b, c) }, run},
		{"another one is in use and a person chooses", []string{run, a}, "", func(save func(string, ...string)) { save(a, a, b) }, a},
		{"the chosen one is not open in this run", []string{run}, "", func(save func(string, ...string)) { save(a, a, b) }, run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cfg := config.Default()
			cfg.KeepAwake, cfg.Roots, cfg.ActiveRoot = false, []string{a, b}, b
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			cfg.Port = 0
			if tc.run != nil {
				cfg.Roots, cfg.ActiveRoot = tc.run, tc.run[0]
			}
			h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			if tc.terminal != "" {
				sess, err := hub.Attach(t.Context(), dir, hub.AttachRequest{Root: tc.terminal})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sess.Close() })
			}
			tc.saves(func(main string, folders ...string) {
				t.Helper()
				if got := saveFolders(t, dir, main, folders...); got["type"] != hub.MsgTypeOK {
					t.Fatalf("%v", got["error"])
				}
			})
			if got := h.Runtime().ActiveRoot(); got != tc.want {
				t.Fatalf("main folder %q, want %q", got, tc.want)
			}
		})
	}
}

// Portal needs a folder for its identity. Without it, the connection never begins.
func TestPortalWithoutItsFolderReportsAFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tunnels"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Tunnel.Provider = 0, false, config.TunnelProviderPortal
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, err := hub.QueryStatus(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if st.TunnelState == "failed" && len(h.Runtime().Failures().Recent(1)) == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %q, %d recorded problems", st.TunnelState, len(h.Runtime().Failures().Recent(1)))
		}
	}
}
