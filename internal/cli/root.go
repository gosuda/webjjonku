package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/tunnel"
)

// Version is the application version injected at build time via ldflags.
// When not injected externally, init resolves it from Go module build info or falls back to "dev".
var Version = "dev"

// Commit is the VCS revision injected at build time via ldflags.
var Commit = "dev"

func init() {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	if (Version == "" || Version == "dev") && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		Version = strings.TrimPrefix(bi.Main.Version, "v")
	}
	if Commit == "" || Commit == "dev" {
		for _, setting := range bi.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				rev := setting.Value
				if len(rev) > 7 {
					rev = rev[:7]
				}
				Commit = rev
				break
			}
		}
	}
}

// cliFlags holds global persistent flag values scoped to a single NewRootCmd instance.
type cliFlags struct {
	configDir string
	profile   string
	json      bool
}

// hubStartFlags holds startup flags shared by up, serve, and hidden _hub commands.
type hubStartFlags struct {
	port           int
	basePath       string
	publicURL      string
	key            string
	relayURL       string
	relayToken     string
	tunnelSpec     string
	tunnelOpts     []string
	trustProxy     bool
	readOnly       bool
	noShell        bool
	noPush         bool
	noSecretShield bool
	keepHub        bool
}

type cliOutput struct {
	w   io.Writer
	err error
}

func (out *cliOutput) Write(p []byte) (int, error) {
	if out.err != nil {
		return 0, out.err
	}
	n, err := out.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	out.err = err
	return n, err
}

func writeCLIJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

const endpointNotice = "Keep Magic Links, Bearer keys and OAuth approval keys private.\n'rotate-link' replaces generated keys, not pinned keys.\n'revoke' invalidates issued OAuth tokens."

// NewRootCmd builds the root Cobra command for the v2 Web MCP CLI.
func NewRootCmd() *cobra.Command {
	flags := &cliFlags{}

	rootCmd := &cobra.Command{
		Use:           "webjjonku",
		Short:         "Share local directories with MCP clients over HTTP.",
		Version:       fmt.Sprintf("%s (%s)", Version, Commit),
		SilenceErrors: true,
		SilenceUsage:  true,
		Example:       "  webjjonku up       # Attach the current directory. Press Ctrl+C to detach.\n  webjjonku status   # Show workspaces and connection details.\n  webjjonku doctor   # Check the profile and its dependencies.",
	}

	rootCmd.Long = rootCmd.Short + "\n" + endpointNotice
	rootCmd.SetFlagErrorFunc(usageError)

	rootCmd.PersistentFlags().StringVar(&flags.configDir, "config-dir", "", "Base config directory (fallback: WEBJJONKU_CONFIG_DIR, then OS default)")
	rootCmd.PersistentFlags().StringVar(&flags.profile, "profile", "", "Profile (fallback: WEBJJONKU_PROFILE, nearest .webjjonku-profile, then default)")
	rootCmd.PersistentFlags().BoolVar(&flags.json, "json", false, "Print JSON, which may include credentials")

	rootCmd.AddCommand(newUpCmd(flags))
	rootCmd.AddCommand(newServeCmd(flags))
	rootCmd.AddCommand(newInternalHubCmd(flags))
	rootCmd.AddCommand(newStatusCmd(flags))
	rootCmd.AddCommand(newDownCmd(flags))
	rootCmd.AddCommand(newRotateLinkCmd(flags))
	rootCmd.AddCommand(newRevokeCmd(flags))
	rootCmd.AddCommand(newConfigCmd(flags))
	rootCmd.AddCommand(newDoctorCmd(flags))
	rootCmd.AddCommand(newFailuresCmd(flags))
	rootCmd.AddCommand(newUpdateCmd(flags))
	rootCmd.AddCommand(newLicenseCmd(flags))
	rootCmd.AddCommand(newRelayCmd())
	setLeafArgs(rootCmd)

	return rootCmd
}

func usageError(cmd *cobra.Command, err error) error {
	return fmt.Errorf("%w\nRun '%s --help' for usage.", err, cmd.CommandPath())
}

func setLeafArgs(cmd *cobra.Command) {
	for _, child := range cmd.Commands() {
		setLeafArgs(child)
	}
	if !cmd.Runnable() || cmd.HasSubCommands() {
		return
	}
	validate := cmd.Args
	if validate == nil {
		validate = cobra.ExactArgs(0)
	}
	cmd.Args = func(c *cobra.Command, args []string) error {
		if err := validate(c, args); err != nil {
			return usageError(c, err)
		}
		return nil
	}
}

// Execute runs the CLI with the provided context.
func Execute(ctx context.Context) error {
	return NewRootCmd().ExecuteContext(ctx)
}

func bindHubStartFlags(cmd *cobra.Command, f *hubStartFlags) {
	cmd.Flags().IntVar(&f.port, "port", 0, fmt.Sprintf("Override the saved profile port (initially %d; 0 picks a free port)", config.DefaultPort))
	cmd.PreRunE = func(c *cobra.Command, _ []string) error {
		if c.Flags().Changed("port") && (f.port < 0 || f.port > 65535) {
			return usageError(c, fmt.Errorf("--port must be between 0 and 65535, got %d", f.port))
		}
		return nil
	}
	cmd.Flags().StringVar(&f.basePath, "base-path", "", "Reverse-proxy sub-path prefix (e.g. /jjonku)")
	cmd.Flags().StringVar(&f.publicURL, "public-url", "", "External HTTPS base URL (e.g. https://example.com/jjonku)")
	cmd.Flags().StringVar(&f.key, "key", "", "Pin one key for Magic Link, Bearer and OAuth approval (saved key before WEBJJONKU_KEY)")
	cmd.Flags().StringVar(&f.relayURL, "relay", "", "Outbound relay server URL (e.g. https://relay.example.com)")
	cmd.Flags().StringVar(&f.relayToken, "relay-token", "", "Relay token (saved token before WEBJJONKU_RELAY_TOKEN)")
	cmd.Flags().StringVar(&f.tunnelSpec, "tunnel", "", "Outbound tunnel provider (e.g. portal, portal=https://s-h.day, relay=https://..., off)")
	cmd.Flags().StringArrayVar(&f.tunnelOpts, "tunnel-opt", nil, "Provider-specific tunnel option (e.g. portal.service=my-box, portal.monitor=true)")
	_ = cmd.Flags().MarkHidden("tunnel-opt")
	cmd.Flags().BoolVar(&f.trustProxy, "trust-proxy", false, "Rate-limit by forwarded IP only if a trusted proxy strips or overwrites X-Forwarded-For and X-Real-IP on every request")
	cmd.Flags().BoolVar(&f.readOnly, "read-only", false, "Disable file writes and git mutations")
	cmd.Flags().BoolVar(&f.noShell, "no-shell", false, "Disable shell execution tools")
	cmd.Flags().BoolVar(&f.noPush, "no-push", false, "Disable git push capability")
	cmd.Flags().BoolVar(&f.noSecretShield, "no-secret-shield", false, "Disable secret shield scanning")
	cmd.Flags().BoolVar(&f.keepHub, "keep-hub", false, "Keep profile hub running after all attached terminals exit")
}

func resolveProfileAndDir(cwd string, flags *cliFlags) (profile, source, configDir string, err error) {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	profile, source, err = hub.ResolveProfile(cwd, flags.profile)
	if err != nil {
		return "", "", "", err
	}
	configDir, err = hub.ResolveConfigDir(flags.configDir, profile)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve config dir: %w", err)
	}
	return profile, source, configDir, nil
}

func applyHubStartOverrides(cfg *config.Config, cmd *cobra.Command, f *hubStartFlags) error {
	if cfg == nil || cmd == nil || f == nil {
		return nil
	}
	applyHubAddr(cfg, cmd, f)
	applyHubRelay(cfg, cmd, f)
	if err := applyHubTunnel(cfg, cmd, f); err != nil {
		return err
	}
	applyHubAccess(cfg, cmd, f)
	return nil
}

func applyHubAddr(cfg *config.Config, cmd *cobra.Command, f *hubStartFlags) {
	if cmd.Flags().Changed("port") {
		cfg.Port = f.port
	}
	if cmd.Flags().Changed("base-path") {
		cfg.BasePath = strings.TrimSpace(f.basePath)
	}
	if cmd.Flags().Changed("public-url") {
		cfg.PublicURL = strings.TrimSpace(f.publicURL)
	}
	if cmd.Flags().Changed("key") {
		cfg.Auth.StaticKey = strings.TrimSpace(f.key)
	} else if envKey := strings.TrimSpace(os.Getenv("WEBJJONKU_KEY")); envKey != "" && cfg.Auth.StaticKey == "" {
		cfg.Auth.StaticKey = envKey
	}
}

func applyHubRelay(cfg *config.Config, cmd *cobra.Command, f *hubStartFlags) {
	if cmd.Flags().Changed("relay") {
		cfg.Relay.URL = strings.TrimSpace(f.relayURL)
		if cfg.Relay.URL != "" {
			cfg.Tunnel.Provider = config.TunnelProviderRelay
		} else if cfg.Tunnel.Provider == config.TunnelProviderRelay {
			cfg.Tunnel.Provider = ""
		}
	}
	if cmd.Flags().Changed("relay-token") {
		cfg.Relay.Token = strings.TrimSpace(f.relayToken)
	} else if envTok := strings.TrimSpace(os.Getenv("WEBJJONKU_RELAY_TOKEN")); envTok != "" && cfg.Relay.Token == "" {
		cfg.Relay.Token = envTok
	}
}

func applyHubTunnel(cfg *config.Config, cmd *cobra.Command, f *hubStartFlags) error {
	if cmd.Flags().Changed("tunnel") {
		if err := tunnel.ApplySpec(cfg, f.tunnelSpec); err != nil {
			return err
		}
	}
	for _, opt := range f.tunnelOpts {
		if err := tunnel.ApplyOpt(cfg, opt); err != nil {
			return err
		}
	}
	return nil
}

func applyHubAccess(cfg *config.Config, cmd *cobra.Command, f *hubStartFlags) {
	if cmd.Flags().Changed("trust-proxy") {
		cfg.TrustProxy = f.trustProxy
	}
	if cmd.Flags().Changed("read-only") {
		cfg.AllowWrite = !f.readOnly
	}
	if cmd.Flags().Changed("no-shell") {
		cfg.AllowShell = !f.noShell
	}
	if cmd.Flags().Changed("no-push") {
		cfg.Git.AllowPush = !f.noPush
	}
	if cmd.Flags().Changed("no-secret-shield") {
		cfg.ShieldSecrets = !f.noSecretShield
	}
}
