//go:build unix

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"gosuda.org/webjjonku/gui/internal/app"
	"gosuda.org/webjjonku/internal/control"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/platform"
)

// The CLI keeps its files in XDG_CONFIG_HOME, which many people set only in the profile of
// their shell. A program that starts from an icon does not have it.
func TestTheWindowUsesTheConfigDirectoryOfTheTerminal(t *testing.T) {
	const line = "export XDG_CONFIG_HOME=\"$HOME/of the shell\"\n"
	for name, tc := range map[string]struct{ profile, session, want string }{
		"only in the shell":   {line, "", "of the shell"},
		"nowhere":             {"", "", ".config"},
		"also in the session": {line, "of the session", "of the session"},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(tc.profile), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{
				"HOME": home, "SHELL": "/bin/sh", "TERM": "", platform.EnvConfigDir: "", hub.ProfileEnvVar: "",
				"XDG_CONFIG_HOME": filepath.Join(home, tc.session),
				"_":               "/usr/bin/webjjonku-gui", // from the shell that started the desktop session
			} {
				t.Setenv(name, value)
			}
			if tc.session == "" {
				os.Unsetenv("XDG_CONFIG_HOME")
			}

			var out bytes.Buffer
			err := run(t.Context(), nil, &out, func(_ context.Context, s *control.Service, o app.Options) error {
				st, err := s.State(t.Context(), o.Profile)
				if want := filepath.Join(home, tc.want, "webjjonku"); err == nil && st.ConfigDir != want {
					t.Errorf("config directory %s, want %s", st.ConfigDir, want)
				}
				return err
			})
			if err != nil || out.Len() > 0 {
				t.Errorf("%v, output %q", err, out.String())
			}
		})
	}
}
