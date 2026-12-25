//go:build !js

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gosuda.org/webjjonku/gui/internal/app"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/platform"
)

func TestOptions(t *testing.T) {
	for args, want := range map[string]string{
		"--port 4000": "need --web", "--no-open": "need --web", "--web --port 70000": "between 0 and 65535",
		"--lang fr": "en or ko", "extra": `unknown argument "extra"`,
	} {
		if _, err := parse(strings.Fields(args), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", args, err, want)
		}
	}
	o, err := parse(strings.Fields("--web --port 4000 --no-open --lang ko --profile work"), &bytes.Buffer{})
	if err != nil || !o.web || o.port != 4000 || !o.noOpen || o.language != "ko" || o.profile != "work" {
		t.Errorf("%+v, %v", o, err)
	}
}

func TestTheEndSaysWhatEveryHubDoes(t *testing.T) {
	for want, o := range map[string]api.Owned{
		"the Hub keeps running. Stop it with: webjjonku down --profile work":                              {Hub: true},
		"Hub keeps running. Stop it with: webjjonku down":                                                 {Folders: []string{"/blog"}},
		"the Hub stops too, unless a terminal uses it.":                                                   {Folders: []string{"/blog"}, Ends: true},
		"an older version or does not answer. See if it still runs with: webjjonku status --profile work": {Folders: []string{"/blog"}, Unsure: true},
	} {
		o.Profile = "work"
		var out strings.Builder
		farewell(&out, []api.Owned{o}, "")
		if text := out.String(); !strings.Contains(text, want) || strings.Contains(text, "/blog") != (o.Folders != nil) || strings.Count(text, "the Hub") != 1 {
			t.Errorf("%+v: %q, want %q", o, text, want)
		}
		// Without the option, the command would stop or show a Hub of the usual directory.
		out.Reset()
		farewell(&out, []api.Owned{o}, `D:\my config`)
		if text := out.String(); strings.Contains(text, " --profile work --config-dir \"D:\\my config\"\n") != strings.Contains(want, "webjjonku") {
			t.Errorf("%+v with its own directory: %q", o, text)
		}
	}
}

// A program that a person starts from an icon does not have the variables of their
// terminal before loadShellEnv.
func TestTheWindowUsesTheEnvironmentOfTheTerminal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(platform.EnvConfigDir, "")
	t.Setenv(hub.ProfileEnvVar, "")
	defer func(old func() error) { loadShellEnv = old }(loadShellEnv)
	for name, tc := range map[string]struct {
		load func() error
		want string
	}{
		"loaded": {func() error { return os.Setenv(hub.ProfileEnvVar, "from-shell") }, "from-shell"},
		"failed": {func() error { return errors.New("no shell") }, hub.DefaultProfile},
	} {
		os.Unsetenv(hub.ProfileEnvVar)
		os.Setenv(platform.EnvConfigDir, dir)
		loadShellEnv = tc.load
		shown := ""
		var out bytes.Buffer
		err := run(t.Context(), nil, &out, func(_ context.Context, s *control.Service, o app.Options) error {
			shown = o.Profile
			st, err := s.State(t.Context(), o.Profile)
			if err == nil && !strings.HasPrefix(st.ConfigDir, dir) {
				t.Errorf("%s: config directory %s", name, st.ConfigDir)
			}
			return err
		})
		if err != nil || shown != tc.want {
			t.Errorf("%s: profile %q (%v), want %q", name, shown, err, tc.want)
		}
		if failed := name == "failed"; strings.Contains(out.String(), "no shell") != failed {
			t.Errorf("%s: output %q", name, out.String())
		}
	}
}

func TestTheDoorwayKeepsTheTokenOutOfTheArguments(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	const link = "http://127.0.0.1:4000/#t=SECRET"
	opened := ""
	d := &doorway{open: func(file string) error { opened = file; return nil }}
	if err := d.lead(link); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(opened) != filepath.Clean(os.TempDir()) {
		t.Errorf("the page is in %s", filepath.Dir(opened))
	}
	page, err := os.ReadFile(opened)
	if err != nil || !filepath.IsAbs(opened) || strings.Contains(opened, "SECRET") || !strings.Contains(string(page), "url="+link) {
		t.Errorf("opened %s with %s (%v)", opened, page, err)
	}
	d.close()
	if _, err := os.Stat(opened); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is still there: %v", err)
	}
	d.open = func(file string) error { opened = file; return errors.New("no browser") }
	if err := d.lead(link); err == nil {
		t.Error("a failed start of the browser is not reported")
	}
	if _, err := os.Stat(opened); !errors.Is(err, os.ErrNotExist) {
		t.Error("the file stays after a failure")
	}
}

// Firefox on Ubuntu is a snap package. It has its own /tmp, and it reads only the files of the
// home folder that are not hidden.
func TestABrowserInASnapPackageCanReadTheDoorway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	opened := ""
	d := &doorway{open: func(file string) error { opened = file; return nil }, snaps: t.TempDir()}
	if err := d.lead("http://127.0.0.1:4000/"); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(opened) != home || strings.HasPrefix(filepath.Base(opened), ".") {
		t.Errorf("the browser gets %s, which it cannot read", opened)
	}
	if d.close(); len(list(t, home)) != 0 {
		t.Error("the file is still there")
	}

	t.Setenv("HOME", filepath.Join(home, "gone"))
	t.Setenv("USERPROFILE", filepath.Join(home, "gone"))
	if err := d.lead("http://127.0.0.1:4000/"); err != nil {
		t.Errorf("without a home folder: %v", err)
	}
	d.close()
}

func list(t *testing.T, folder string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}
