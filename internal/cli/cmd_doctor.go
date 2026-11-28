package cli

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
)

func newDoctorCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run system diagnostics and verify dependencies",
		RunE: func(c *cobra.Command, args []string) error {
			profile, source, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}

			checks := map[string]any{
				"version":        Version,
				"commit":         Commit,
				"go_version":     runtime.Version(),
				"os":             runtime.GOOS,
				"arch":           runtime.GOARCH,
				"profile":        profile,
				"profile_source": source,
				"config_dir":     configDir,
			}

			_, rgErr := exec.LookPath("rg")
			checks["ripgrep"] = rgErr == nil
			_, gitErr := exec.LookPath("git")
			checks["git"] = gitErr == nil

			lsps := []string{"gopls", "typescript-language-server", "rust-analyzer", "pyright-langserver", "clangd"}
			lspStatus := map[string]bool{}
			for _, l := range lsps {
				_, lookErr := exec.LookPath(l)
				lspStatus[l] = lookErr == nil
			}
			checks["lsp_binaries"] = lspStatus

			cfg, cfgErr := config.Load(configDir)
			checks["config_valid"] = cfgErr == nil
			if cfgErr != nil {
				checks["config_error"] = cfgErr.Error()
			} else {
				checks["allowed_git_emails"] = cfg.Git.AllowedGitEmails
			}

			st, hubErr := hub.QueryStatus(c.Context(), configDir)
			checks["hub_running"] = hubErr == nil && st != nil
			if hubErr == nil && st != nil {
				checks["hub_pid"] = st.PID
				checks["hub_port"] = st.Port
				checks["hub_mounts"] = len(st.Mounts)
				checks["relay_connected"] = st.RelayConnected
			}

			if recs, fErr := failure.LoadRecords(configDir, 100, ""); fErr == nil {
				checks["recorded_failures"] = len(recs)
			}

			status := "healthy"
			if cfgErr != nil || gitErr != nil {
				status = "degraded"
			}
			checks["status"] = status

			w := c.OutOrStdout()
			data, err := json.MarshalIndent(checks, "", "  ")
			if err != nil {
				return err
			}
			if flags.json {
				fmt.Fprintln(w, string(data))
				return nil
			}
			fmt.Fprintln(w, "System Diagnostics Report:")
			fmt.Fprintln(w, string(data))
			return nil
		},
	}
}
