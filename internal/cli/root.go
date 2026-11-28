package cli

import (
	"context"
	"fmt"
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

// NewRootCmd builds the root Cobra command for the v2 Web MCP CLI.
func NewRootCmd() *cobra.Command {
	flags := &cliFlags{}

	rootCmd := &cobra.Command{
		Use:           "webjjonku",
		Short:         "Lightweight agentic Web MCP server with Multi-Attach hubs and profile isolation",
		Long:          "webjjonku exposes local developer directories to Web MCP clients (Gemini, ChatGPT, and HTTP MCP clients) via Magic Link, Bearer token, or lightweight OAuth 2.1.",
		Version:       fmt.Sprintf("%s (%s)", Version, Commit),
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	rootCmd.PersistentFlags().StringVar(&flags.configDir, "config-dir", "", "Custom base configuration directory")
	rootCmd.PersistentFlags().StringVar(&flags.profile, "profile", "", "Profile name (overrides WEBJJONKU_PROFILE and .webjjonku-profile)")
	rootCmd.PersistentFlags().BoolVar(&flags.json, "json", false, "Output results in JSON format")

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
	rootCmd.AddCommand(newLicenseCmd(flags))
	rootCmd.AddCommand(newRelayCmd(flags))

	return rootCmd
}

// Execute runs the CLI with the provided context.
func Execute(ctx context.Context) error {
	return NewRootCmd().ExecuteContext(ctx)
}

func bindHubStartFlags(cmd *cobra.Command, f *hubStartFlags) {
	cmd.Flags().IntVar(&f.port, "port", -1, "Local MCP HTTP server port")
	cmd.Flags().StringVar(&f.basePath, "base-path", "", "Reverse-proxy sub-path prefix (e.g. /jjonku)")
	cmd.Flags().StringVar(&f.publicURL, "public-url", "", "External HTTPS base URL (e.g. https://example.com/jjonku)")
	cmd.Flags().StringVar(&f.key, "key", "", "Pin a static Magic Link / Bearer key (or set WEBJJONKU_KEY)")
	cmd.Flags().StringVar(&f.relayURL, "relay", "", "Outbound relay server URL (e.g. https://relay.example.com)")
	cmd.Flags().StringVar(&f.relayToken, "relay-token", "", "Relay authentication token (or set WEBJJONKU_RELAY_TOKEN)")
	cmd.Flags().StringVar(&f.tunnelSpec, "tunnel", "", "Outbound tunnel provider (e.g. portal, portal=https://s-h.day, relay=https://..., off)")
	cmd.Flags().StringArrayVar(&f.tunnelOpts, "tunnel-opt", nil, "Provider-specific tunnel option (e.g. portal.service=my-box, portal.monitor=true)")
	_ = cmd.Flags().MarkHidden("tunnel-opt")
	cmd.Flags().BoolVar(&f.trustProxy, "trust-proxy", false, "Trust X-Forwarded-For / X-Real-IP for rate limiting")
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
	if cmd.Flags().Changed("port") && f.port >= 0 {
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
	return nil
}
