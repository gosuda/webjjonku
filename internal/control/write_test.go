package control

import (
	"encoding/json"
	"net"
	"path/filepath"
	"slices"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/settings"
)

// Another program can start the Hub after a save looked for one, and before it writes the
// file. That Hub has the old folders, and must open and close them as each other Hub does.
func TestSaveWhileTheHubOfAnotherProgramStarts(t *testing.T) {
	folder := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dir, old, added := folder(), folder(), folder()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Roots = ln.Addr().(*net.TCPAddr).Port, false, []string{old}
	_ = ln.Close()
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	s := New(Options{BaseConfigDir: dir})
	t.Cleanup(func() { _ = s.Close() })
	p, err := s.profile("")
	if err != nil {
		t.Fatal(err)
	}
	before, err := p.saved(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	started := *cfg
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Profile: hub.DefaultProfile, Config: &started, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	roots, _ := json.Marshal([]string{added})
	vals := map[string]json.RawMessage{settings.Roots: roots, settings.ActiveRoot: json.RawMessage(`""`)}
	after, err := before.with(vals)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.write(t.Context(), p, before, after, vals); err != nil {
		t.Fatal(err)
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, m := range st.Mounts {
		open = append(open, m.Root)
	}
	saved, err := config.Load(dir)
	if err != nil || !slices.Equal(open, []string{added}) || !slices.Equal(saved.Roots, open) {
		t.Fatalf("open: %q, saved: %q, want %q (%v)", open, saved.Roots, added, err)
	}
}
