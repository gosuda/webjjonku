package cli

import (
	"testing"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
)

type spawnHubSettings struct {
	trustProxy, allowWrite, allowShell, allowPush, shieldSecrets, keepHub bool
}

func TestSpawnHubBooleanOverridesMatchForeground(t *testing.T) {
	t.Parallel()

	restricted := spawnHubSettings{trustProxy: true}
	permitted := spawnHubSettings{allowWrite: true, allowShell: true, allowPush: true, shieldSecrets: true}
	for _, tc := range []struct {
		name        string
		args        []string
		saved, want spawnHubSettings
	}{
		{"omitted", nil, restricted, restricted},
		{"false", []string{"--trust-proxy=false", "--read-only=false", "--no-shell=false", "--no-push=false", "--no-secret-shield=false", "--keep-hub=false"}, restricted, permitted},
		{"true", []string{"--trust-proxy=true", "--read-only=true", "--no-shell=true", "--no-push=true", "--no-secret-shield=true", "--keep-hub=true"}, permitted, spawnHubSettings{trustProxy: true, keepHub: true}},
		{"mixed", []string{"--trust-proxy=false", "--read-only", "--no-shell=false", "--keep-hub"}, spawnHubSettings{trustProxy: true, allowWrite: true, allowPush: true}, spawnHubSettings{allowShell: true, allowPush: true, keepHub: true}},
		{"independent overrides", []string{"--no-push=false", "--no-secret-shield=true"}, spawnHubSettings{shieldSecrets: true}, spawnHubSettings{allowPush: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up, flags, foreground := parseSpawnHubSettings(t, "up", tc.args, tc.saved)
			args, _ := buildSpawnHubArgs(up, flags)
			child, _, background := parseSpawnHubSettings(t, "_hub", args, tc.saved)
			if foreground != tc.want || background != tc.want {
				t.Errorf("foreground = %+v, background = %+v, want %+v", foreground, background, tc.want)
			}
			for _, name := range []string{"trust-proxy", "read-only", "no-shell", "no-push", "no-secret-shield", "keep-hub"} {
				if got, want := child.Flags().Changed(name), up.Flags().Changed(name); got != want {
					t.Errorf("_hub --%s changed = %t, want %t", name, got, want)
				}
			}
		})
	}
}

func parseSpawnHubSettings(t *testing.T, name string, args []string, saved spawnHubSettings) (*cobra.Command, *hubStartFlags, spawnHubSettings) {
	t.Helper()
	cmd := &cobra.Command{Use: name}
	var flags hubStartFlags
	bindHubStartFlags(cmd, &flags)
	if err := cmd.ParseFlags(append([]string{"--key=", "--relay-token="}, args...)); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	cfg := &config.Config{
		TrustProxy:    saved.trustProxy,
		AllowWrite:    saved.allowWrite,
		AllowShell:    saved.allowShell,
		Git:           config.GitConfig{AllowPush: saved.allowPush},
		ShieldSecrets: saved.shieldSecrets,
	}
	if err := applyHubStartOverrides(cfg, cmd, &flags); err != nil {
		t.Fatalf("apply %s overrides: %v", name, err)
	}
	return cmd, &flags, spawnHubSettings{cfg.TrustProxy, cfg.AllowWrite, cfg.AllowShell, cfg.Git.AllowPush, cfg.ShieldSecrets, flags.keepHub}
}
