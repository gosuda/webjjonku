package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
)

type doctorReport struct {
	profile, source, configDir string
	gitErr, rgErr              error
	lsps                       map[string]bool
	configErr                  error
	allowedGitEmails           []string
	provider, identityMode     string
	live                       *hub.Status
	hubErr                     error
	failureCount               int
	failureErr                 error
}

func newDoctorCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run system diagnostics and verify dependencies",
		RunE: func(c *cobra.Command, args []string) error {
			profile, source, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}
			r := doctorReport{profile: profile, source: source, configDir: configDir}
			_, r.rgErr = exec.LookPath("rg")
			_, r.gitErr = exec.LookPath("git")
			r.lsps = make(map[string]bool)
			for _, name := range []string{"gopls", "typescript-language-server", "rust-analyzer", "pyright-langserver", "clangd"} {
				_, lookErr := exec.LookPath(name)
				r.lsps[name] = lookErr == nil
			}

			cfg, err := config.Load(configDir)
			r.configErr = err
			if err == nil {
				r.allowedGitEmails = cfg.Git.AllowedGitEmails
				r.provider = cfg.EffectiveTunnelProvider()
			}
			if r.provider == config.TunnelProviderPortal {
				idPath := filepath.Join(configDir, "tunnels", "portal", "identity.json")
				if fi, statErr := os.Stat(idPath); statErr == nil {
					r.identityMode = fmt.Sprintf("%04o", fi.Mode().Perm())
				} else {
					r.identityMode = "not_initialized"
				}
			}

			r.live, r.hubErr = hub.QueryStatus(c.Context(), configDir)
			recs, err := failure.LoadRecords(configDir, failure.MaxListLimit, "")
			r.failureCount, r.failureErr = len(recs), err

			w := c.OutOrStdout()
			if flags.json {
				return r.printJSON(w)
			}
			out := bufio.NewWriter(w)
			r.printText(out)
			return out.Flush()
		},
	}
}

func (r *doctorReport) localStatus() string {
	if r.configErr != nil || r.gitErr != nil {
		return "degraded"
	}
	return "healthy"
}

func (r *doctorReport) printJSON(w io.Writer) error {
	checks := map[string]any{
		"version":        Version,
		"commit":         Commit,
		"go_version":     runtime.Version(),
		"os":             runtime.GOOS,
		"arch":           runtime.GOARCH,
		"profile":        r.profile,
		"profile_source": r.source,
		"config_dir":     r.configDir,
		"ripgrep":        r.rgErr == nil,
		"git":            r.gitErr == nil,
		"lsp_binaries":   r.lsps,
		"config_valid":   r.configErr == nil,
		"hub_running":    r.live != nil,
		"status":         r.localStatus(),
	}
	if r.configErr != nil {
		checks["config_error"] = r.configErr.Error()
	} else {
		checks["allowed_git_emails"] = r.allowedGitEmails
		checks["tunnel_provider"] = r.provider
		if r.identityMode != "" {
			checks["portal_identity_mode"] = r.identityMode
		}
	}
	if st := r.live; st != nil {
		checks["hub_pid"] = st.PID
		checks["hub_port"] = st.Port
		checks["hub_mounts"] = len(st.Mounts)
		checks["relay_connected"] = st.RelayConnected
		if st.TunnelProvider != "" {
			checks["tunnel_provider"] = st.TunnelProvider
			checks["tunnel_state"] = st.TunnelState
		}
	}
	if r.failureErr == nil {
		checks["recorded_failures"] = r.failureCount
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(checks)
}

func (r *doctorReport) printText(w io.Writer) {
	fmt.Fprintf(w, "Local checks: %s (config and Git)\n", r.localStatus())
	switch {
	case errors.Is(r.hubErr, hub.ErrHubOffline):
		fmt.Fprintln(w, "Hub: offline")
	case r.hubErr != nil:
		fmt.Fprintf(w, "Hub: status query failed: %v\n", r.hubErr)
	default:
		fmt.Fprintf(w, "Hub: running (PID %d, port %d, mounts: %d)\n", r.live.PID, r.live.Port, len(r.live.Mounts))
	}
	fmt.Fprintf(w, "Profile: %s (source: %s)\n", r.profile, r.source)
	fmt.Fprintf(w, "Config dir: %s\n", r.configDir)
	fmt.Fprintf(w, "Runtime: webjjonku %s (commit %s), %s, %s/%s\n", Version, Commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	if r.configErr != nil {
		fmt.Fprintf(w, "Config: invalid: %v\n", r.configErr)
		fmt.Fprintln(w, "Configured tunnel: unknown (invalid config)")
	} else {
		fmt.Fprintf(w, "Config: valid (allowed Git emails: %d)\n", len(r.allowedGitEmails))
		fmt.Fprintf(w, "Configured tunnel: %s\n", cmp.Or(r.provider, "off"))
		if r.identityMode != "" {
			fmt.Fprintf(w, "Portal identity mode: %s\n", strings.ReplaceAll(r.identityMode, "_", " "))
		}
	}
	if st := r.live; st != nil {
		if st.TunnelProvider == config.TunnelProviderOff {
			fmt.Fprintln(w, "Live tunnel: off")
		} else {
			fmt.Fprintf(w, "Live tunnel: %s (state: %s, relay connected: %t)\n", st.TunnelProvider, cmp.Or(st.TunnelState, "unknown"), st.RelayConnected)
		}
	}
	fmt.Fprintln(w, "Git:", doctorToolStatus(r.gitErr))
	fmt.Fprintln(w, "ripgrep (rg, optional):", doctorToolStatus(r.rgErr))
	var missing []string
	for name, found := range r.lsps {
		if !found {
			missing = append(missing, name)
		}
	}
	fmt.Fprintf(w, "LSPs (optional): %d/%d found", len(r.lsps)-len(missing), len(r.lsps))
	if len(missing) != 0 {
		slices.Sort(missing)
		fmt.Fprint(w, "; missing: ", strings.Join(missing, ", "))
	}
	fmt.Fprintln(w)
	if r.failureErr != nil {
		fmt.Fprintf(w, "Recorded failures: unavailable: %v\n", r.failureErr)
	} else {
		fmt.Fprintf(w, "Recorded failures: %d (limit %d)\n", r.failureCount, failure.MaxListLimit)
	}
	fmt.Fprintln(w, "Next:", r.nextStep())
}

func (r *doctorReport) nextStep() string {
	switch {
	case r.configErr != nil:
		return "fix config.json in the config directory above, then run `webjjonku doctor` again."
	case r.gitErr != nil:
		return "install Git or add git to PATH, then run `webjjonku doctor` again."
	case errors.Is(r.hubErr, hub.ErrHubOffline):
		return "run `webjjonku up` in a workspace to start the Hub."
	case r.hubErr != nil:
		return "run `webjjonku status` to retry the Hub query."
	default:
		return "run `webjjonku status` to inspect mounts and endpoints."
	}
}

func doctorToolStatus(err error) string {
	if err != nil {
		return "missing from PATH"
	}
	return "found"
}
