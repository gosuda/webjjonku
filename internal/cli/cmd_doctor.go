package cli

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/doctor"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
)

type doctorReport struct{ doctor.Report }

func newDoctorCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run system diagnostics and verify dependencies",
		RunE: func(c *cobra.Command, args []string) error {
			profile, source, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}
			r := doctorReport{doctor.Collect(c.Context(), profile, source, configDir)}

			w := &cliOutput{w: c.OutOrStdout()}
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
	if !r.Healthy() {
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
		"profile":        r.Profile,
		"profile_source": r.Source,
		"config_dir":     r.ConfigDir,
		"ripgrep":        r.RipgrepErr == nil,
		"git":            r.GitErr == nil,
		"lsp_binaries":   r.LanguageServers,
		"config_valid":   r.ConfigErr == nil,
		"hub_running":    r.Live != nil,
		"status":         r.localStatus(),
	}
	if r.ConfigErr != nil {
		checks["config_error"] = r.ConfigErr.Error()
	} else {
		checks["allowed_git_emails"] = r.AllowedGitEmails
		checks["tunnel_provider"] = r.Provider
		if r.IdentityMode != "" {
			checks["portal_identity_mode"] = r.IdentityMode
			checks["portal_version"] = r.PortalVersion
		}
	}
	if st := r.Live; st != nil {
		checks["hub_pid"] = st.PID
		checks["hub_port"] = st.Port
		checks["hub_mounts"] = len(st.Mounts)
		checks["relay_connected"] = st.RelayConnected
		if st.TunnelProvider != "" {
			checks["tunnel_provider"] = st.TunnelProvider
			checks["tunnel_state"] = st.TunnelState
		}
	}
	if r.FailureErr == nil {
		checks["recorded_failures"] = r.FailureCount
	}
	return writeCLIJSON(w, checks)
}

func (r *doctorReport) printText(w io.Writer) {
	fmt.Fprintf(w, "Local checks: %s (config and Git)\n", r.localStatus())
	switch {
	case errors.Is(r.HubErr, hub.ErrHubOffline):
		fmt.Fprintln(w, "Hub: offline")
	case r.HubErr != nil:
		fmt.Fprintf(w, "Hub: status query failed: %v\n", r.HubErr)
	default:
		fmt.Fprintf(w, "Hub: running (PID %d, port %d, mounts: %d)\n", r.Live.PID, r.Live.Port, len(r.Live.Mounts))
	}
	fmt.Fprintf(w, "Profile: %s (source: %s)\n", r.Profile, r.Source)
	fmt.Fprintf(w, "Config dir: %s\n", r.ConfigDir)
	fmt.Fprintf(w, "Runtime: webjjonku %s (commit %s), %s, %s/%s\n", Version, Commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	if r.ConfigErr != nil {
		fmt.Fprintf(w, "Config: invalid: %v\n", r.ConfigErr)
		fmt.Fprintln(w, "Configured tunnel: unknown (invalid config)")
	} else {
		fmt.Fprintf(w, "Config: valid (allowed Git emails: %d)\n", len(r.AllowedGitEmails))
		fmt.Fprintf(w, "Configured tunnel: %s\n", cmp.Or(r.Provider, "off"))
		if r.IdentityMode != "" {
			fmt.Fprintf(w, "Portal identity mode: %s\n", strings.ReplaceAll(r.IdentityMode, "_", " "))
			fmt.Fprintf(w, "Portal program: %s\n", cmp.Or(r.PortalVersion, "not downloaded yet"))
		}
	}
	if st := r.Live; st != nil {
		if st.TunnelProvider == config.TunnelProviderOff {
			fmt.Fprintln(w, "Live tunnel: off")
		} else {
			fmt.Fprintf(w, "Live tunnel: %s (state: %s, relay connected: %t)\n", st.TunnelProvider, cmp.Or(st.TunnelState, "unknown"), st.RelayConnected)
		}
	}
	fmt.Fprintln(w, "Git:", doctorToolStatus(r.GitErr))
	fmt.Fprintln(w, "ripgrep (rg, optional):", doctorToolStatus(r.RipgrepErr))
	var missing []string
	for name, found := range r.LanguageServers {
		if !found {
			missing = append(missing, name)
		}
	}
	fmt.Fprintf(w, "LSPs (optional): %d/%d found", len(r.LanguageServers)-len(missing), len(r.LanguageServers))
	if len(missing) != 0 {
		slices.Sort(missing)
		fmt.Fprint(w, "; missing: ", strings.Join(missing, ", "))
	}
	fmt.Fprintln(w)
	if r.FailureErr != nil {
		fmt.Fprintf(w, "Recorded failures: unavailable: %v\n", r.FailureErr)
	} else {
		fmt.Fprintf(w, "Recorded failures: %d (limit %d)\n", r.FailureCount, failure.MaxListLimit)
	}
	fmt.Fprintln(w, "Next:", r.nextStep())
}

func (r *doctorReport) nextStep() string {
	switch {
	case r.ConfigErr != nil:
		return "fix config.json in the config directory above, then run `webjjonku doctor` again."
	case r.GitErr != nil:
		return "install Git or add git to PATH, then run `webjjonku doctor` again."
	case errors.Is(r.HubErr, hub.ErrHubOffline):
		return "run `webjjonku up` in a workspace to start the Hub."
	case r.HubErr != nil:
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
