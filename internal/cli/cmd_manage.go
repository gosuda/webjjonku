package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/relay"
)

func newStatusCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "Show hub status, attached workspaces and MCP endpoints",
		Long:    "Show this profile's workspaces and MCP endpoints, or saved endpoints if offline.\n" + endpointNotice,
		Example: "  webjjonku status --profile work",
		RunE: func(c *cobra.Command, args []string) error {
			return runStatusCmd(c, flags)
		},
	}
}

func runStatusCmd(c *cobra.Command, flags *cliFlags) error {
	profile, source, configDir, err := resolveProfileAndDir("", flags)
	if err != nil {
		return err
	}
	out := &cliOutput{w: c.OutOrStdout()}
	st, err := hub.QueryStatus(c.Context(), configDir)
	if err == nil && st != nil {
		return printRunningStatus(out, st, source, flags.json)
	}
	if !errors.Is(err, hub.ErrHubOffline) {
		return err
	}
	return printOfflineStatus(out, flags, profile, source, configDir)
}

func printRunningStatus(out *cliOutput, st *hub.Status, source string, asJSON bool) error {
	if asJSON {
		return writeCLIJSON(out, map[string]any{
			"running":       true,
			"profileSource": source,
			"status":        st,
		})
	}
	fmt.Fprintf(out, "Profile:    %s (%s)\n", st.Profile, source)
	fmt.Fprintf(out, "Status:     running (pid %d, port %d)\n", st.PID, st.Port)
	printEndpointLines(out, *st)
	fmt.Fprintf(out, "Mounts (%d):\n", len(st.Mounts))
	for _, m := range st.Mounts {
		if m.GitEmail != "" {
			fmt.Fprintf(out, "  - [%s] %s (%s)\n", m.Alias, m.Root, m.GitEmail)
		} else {
			fmt.Fprintf(out, "  - [%s] %s\n", m.Alias, m.Root)
		}
	}
	return out.err
}

func printOfflineStatus(out *cliOutput, flags *cliFlags, profile, source, configDir string) error {
	// Offline summary: load persisted config + auth keys so URLs remain inspectable.
	cfg, cfgErr := config.Load(configDir)
	if cfgErr != nil {
		return fmt.Errorf("load config: %w", cfgErr)
	}
	tunnelProvider := cfg.EffectiveTunnelProvider()
	pubBase := statusPubBase(cfg, profile, tunnelProvider)
	authEng, authErr := auth.NewEngine(auth.Options{
		ConfigDir:     configDir,
		Profile:       profile,
		PublicBaseURL: pubBase,
		AuthConfig:    statusAuthCfg(cfg.Auth, tunnelProvider),
		TrustProxy:    cfg.TrustProxy,
	})
	if authErr != nil {
		return fmt.Errorf("load auth state: %w", authErr)
	}
	defer func() { _ = authEng.Close() }()

	if flags.json {
		payload := map[string]any{
			"running":       false,
			"profile":       profile,
			"profileSource": source,
			"configDir":     configDir,
			"magicUrl":      authEng.MagicURL(),
			"mcpUrl":        authEng.MCPURL(),
			"auth":          authEng.Status(),
		}
		if tunnelProvider != "" {
			payload["tunnelProvider"] = tunnelProvider
		}
		return writeCLIJSON(out, payload)
	}

	fmt.Fprintf(out, "Profile:    %s (%s)\n", profile, source)
	fmt.Fprintf(out, "Status:     offline\n")
	fmt.Fprintf(out, "Config Dir: %s\n", configDir)
	if tunnelProvider != "" {
		fmt.Fprintf(out, "Tunnel:     %s (offline)\n", tunnelProvider)
	}
	fmt.Fprintln(out, endpointNotice)
	if u := authEng.MagicURL(); u != "" {
		fmt.Fprintf(out, "Magic Link: %s\n", u)
	}
	if u := authEng.MCPURL(); u != "" {
		fmt.Fprintf(out, "MCP URL:    %s\n", u)
	}
	return out.err
}

func statusPubBase(cfg *config.Config, profile, tunnelProvider string) string {
	rawBase := cfg.BasePath
	if rawBase == "" && tunnelProvider == config.TunnelProviderRelay && strings.TrimSpace(cfg.Relay.URL) != "" {
		rawBase = relay.RelayBasePath(cfg.Relay.URL)
	}
	prefix := config.ProfilePathPrefix(rawBase, profile)
	if tunnelProvider == config.TunnelProviderPortal {
		// Portal Local TLS gives each profile its own dedicated HTTPS origin,
		// so mount directly at root /mcp unless an explicit basePath is set.
		prefix = rawBase
	}
	localBase := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	pubBase := localBase + prefix
	if strings.TrimSpace(cfg.PublicURL) != "" {
		pubBase = strings.TrimRight(cfg.PublicURL, "/")
	} else if tunnelProvider == config.TunnelProviderRelay && strings.TrimSpace(cfg.Relay.URL) != "" {
		if derived := relay.DerivePublicBaseURL(cfg.Relay.URL, profile); derived != "" {
			pubBase = derived
		}
	}
	return pubBase
}

func statusAuthCfg(authCfg config.AuthConfig, tunnelProvider string) config.AuthConfig {
	if tunnelProvider == config.TunnelProviderPortal {
		// Portal mode uses Local TLS + OAuth 2.1 / Bearer (/mcp) only.
		authCfg.MagicLinkEnabled = false
		if !authCfg.OAuthEnabled && !authCfg.BearerEnabled {
			authCfg.OAuthEnabled = true
			authCfg.BearerEnabled = true
		}
	}
	return authCfg
}

func newDownCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Stop the profile hub and detach its workspaces",
		RunE: func(c *cobra.Command, args []string) error {
			profile, _, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}
			out := &cliOutput{w: c.OutOrStdout()}
			err = hub.SendShutdown(c.Context(), configDir)
			if errors.Is(err, hub.ErrHubOffline) {
				if flags.json {
					fmt.Fprintf(out, "{\"ok\":true,\"profile\":%q,\"stopped\":false,\"message\":\"hub not running\"}\n", profile)
				} else {
					fmt.Fprintf(out, "Profile %q hub is not running.\n", profile)
				}
				return out.err
			}
			if err != nil {
				return err
			}
			if flags.json {
				fmt.Fprintf(out, "{\"ok\":true,\"profile\":%q,\"stopped\":true}\n", profile)
			} else {
				fmt.Fprintf(out, "Stopped webjjonku hub for profile %q.\n", profile)
			}
			return out.err
		},
	}
}

func newRotateLinkCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:     "rotate-link",
		Aliases: []string{"rotate"},
		Short:   "Replace generated Magic Link, Bearer and OAuth approval keys",
		Long:    "Replace this profile's generated Magic Link, Bearer and OAuth approval keys.\nA pinned key blocks rotation. Run 'webjjonku config set-key \"\"',\nremove --key and WEBJJONKU_KEY, then restart the hub.\nUse 'webjjonku revoke' to invalidate issued OAuth tokens.",
		RunE: func(c *cobra.Command, args []string) error {
			profile, _, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}

			out := &cliOutput{w: c.OutOrStdout()}
			st, err := hub.SendRotateKeys(c.Context(), configDir)
			if err == nil && st != nil {
				if flags.json {
					return writeCLIJSON(out, map[string]any{
						"ok":       true,
						"mode":     "live",
						"profile":  profile,
						"magicUrl": st.MagicURL,
						"mcpUrl":   st.MCPURL,
					})
				}
				fmt.Fprintf(out, "Rotated keys for profile %q (live hub).\n", profile)
				if st.MagicURL != "" {
					fmt.Fprintf(out, "  - New Magic Link: %s\n", st.MagicURL)
				}
				if st.BearerKey != "" {
					fmt.Fprintf(out, "  - New Bearer Key: %s\n", st.BearerKey)
				}
				return out.err
			}
			if !errors.Is(err, hub.ErrHubOffline) {
				return err
			}

			cfg, err := config.Load(configDir)
			if err != nil {
				return err
			}
			authEng, err := auth.NewEngine(auth.Options{
				ConfigDir:  configDir,
				Profile:    profile,
				AuthConfig: cfg.Auth,
			})
			if err != nil {
				return err
			}
			defer func() { _ = authEng.Close() }()

			mk, bk, _, err := authEng.RotateKeys()
			if err != nil {
				return err
			}
			if flags.json {
				return writeCLIJSON(out, map[string]any{
					"ok":       true,
					"mode":     "offline",
					"profile":  profile,
					"magicKey": mk,
				})
			}
			fmt.Fprintf(out, "Rotated keys for profile %q (offline).\n", profile)
			fmt.Fprintf(out, "  - New Magic Key:  %s\n", mk)
			fmt.Fprintf(out, "  - New Bearer Key: %s\n", bk)
			return out.err
		},
	}
}

func newRevokeCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke",
		Short: "Revoke all OAuth access and refresh tokens",
		Long:  "Revoke this profile's OAuth access and refresh tokens.\nTo replace generated keys, use 'webjjonku rotate-link'.",
		RunE: func(c *cobra.Command, args []string) error {
			profile, _, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}
			out := &cliOutput{w: c.OutOrStdout()}
			_, err = hub.SendRevokeAll(c.Context(), configDir)
			if err == nil {
				if flags.json {
					fmt.Fprintf(out, "{\"ok\":true,\"mode\":\"live\",\"profile\":%q}\n", profile)
				} else {
					fmt.Fprintf(out, "Revoked all OAuth tokens for profile %q (live hub).\n", profile)
				}
				return out.err
			}
			if !errors.Is(err, hub.ErrHubOffline) {
				return err
			}

			cfg, err := config.Load(configDir)
			if err != nil {
				return err
			}
			authEng, err := auth.NewEngine(auth.Options{
				ConfigDir:  configDir,
				Profile:    profile,
				AuthConfig: cfg.Auth,
			})
			if err != nil {
				return err
			}
			defer func() { _ = authEng.Close() }()

			if err := authEng.RevokeAll(); err != nil {
				return err
			}
			if flags.json {
				fmt.Fprintf(out, "{\"ok\":true,\"mode\":\"offline\",\"profile\":%q}\n", profile)
			} else {
				fmt.Fprintf(out, "Revoked all OAuth tokens for profile %q (offline).\n", profile)
			}
			return out.err
		},
	}
}
