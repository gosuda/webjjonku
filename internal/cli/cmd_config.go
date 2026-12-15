package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/tunnel"
)

func parseBoolStrict(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q (expected true/false, 1/0, or yes/no)", s)
	}
}

func newConfigCmd(flags *cliFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "View and modify profile configuration settings",
	}

	cmd.AddCommand(&cobra.Command{
		Use:     "show",
		Aliases: []string{"get"},
		Short:   "Show current profile configuration",
		RunE: func(c *cobra.Command, args []string) error {
			_, _, cd, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}

			var cfg *config.Config
			st, err := hub.QueryStatus(c.Context(), cd)
			if err == nil && st != nil && st.Config != nil {
				cfg = st.Config
			} else if errors.Is(err, hub.ErrHubOffline) || err == nil {
				cfgPath := filepath.Join(cd, config.ConfigFileName)
				if _, statErr := os.Stat(cfgPath); errors.Is(statErr, os.ErrNotExist) {
					cfg = config.Default()
					if saveErr := config.SaveAtomic(cd, cfg); saveErr != nil {
						return fmt.Errorf("initialize config: %w", saveErr)
					}
				} else {
					var loadErr error
					cfg, loadErr = config.Load(cd)
					if loadErr != nil {
						return fmt.Errorf("load config: %w", loadErr)
					}
				}
			} else {
				return err
			}

			data, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				return fmt.Errorf("encode config: %w", err)
			}
			fmt.Fprintln(c.OutOrStdout(), string(data))
			return nil
		},
	})

	mutateConfig := func(c *cobra.Command, patch hub.ConfigPatch, restartNote bool, mutator func(*config.Config) error) error {
		_, _, cd, err := resolveProfileAndDir("", flags)
		if err != nil {
			return err
		}

		st, err := hub.SendConfigPatch(c.Context(), cd, patch)
		if err == nil {
			if flags.json {
				out := map[string]any{"ok": true, "mode": "live", "config": st.Config}
				if restartNote {
					out["restartRequired"] = true
				}
				data, _ := json.MarshalIndent(out, "", "  ")
				fmt.Fprintln(c.OutOrStdout(), string(data))
				return nil
			}
			if restartNote {
				fmt.Fprintln(c.OutOrStdout(), "Configuration updated successfully (live hub). Restart the hub ('webjjonku down' then 'webjjonku up') for tunnel changes to take effect.")
			} else {
				fmt.Fprintln(c.OutOrStdout(), "Configuration updated successfully (live hub).")
			}
			return nil
		}
		if !errors.Is(err, hub.ErrHubOffline) {
			return err
		}

		cfg, loadErr := config.Load(cd)
		if loadErr != nil {
			return fmt.Errorf("cannot update configuration: %w. Fix the file and retry", loadErr)
		}
		if err := mutator(cfg); err != nil {
			return err
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}
		if err := config.SaveAtomic(cd, cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		if flags.json {
			out := map[string]any{"ok": true, "mode": "offline", "config": cfg}
			data, _ := json.MarshalIndent(out, "", "  ")
			fmt.Fprintln(c.OutOrStdout(), string(data))
			return nil
		}
		fmt.Fprintln(c.OutOrStdout(), "Configuration updated successfully (offline).")
		return nil
	}

	addBool := func(name, desc string, buildPatch func(bool) hub.ConfigPatch, mutate func(*config.Config, bool)) {
		cmd.AddCommand(&cobra.Command{
			Use:   fmt.Sprintf("%s <true|false>", name),
			Short: desc,
			Args:  cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				v, err := parseBoolStrict(args[0])
				if err != nil {
					return err
				}
				return mutateConfig(c, buildPatch(v), false, func(cfg *config.Config) error {
					mutate(cfg, v)
					return nil
				})
			},
		})
	}

	addBool("read-only", "Set read-only mode",
		func(v bool) hub.ConfigPatch { w := !v; return hub.ConfigPatch{AllowWrite: &w} },
		func(cfg *config.Config, v bool) { cfg.AllowWrite = !v })
	addBool("shell", "Enable/disable shell execution",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{AllowShell: &v} },
		func(cfg *config.Config, v bool) { cfg.AllowShell = v })
	addBool("git-push", "Enable/disable git push",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{GitAllowPush: &v} },
		func(cfg *config.Config, v bool) { cfg.Git.AllowPush = v })
	addBool("secret-shield", "Enable/disable secret shield",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{ShieldSecrets: &v} },
		func(cfg *config.Config, v bool) { cfg.ShieldSecrets = v })
	addBool("keep-awake", "Enable/disable keep awake",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{KeepAwake: &v} },
		func(cfg *config.Config, v bool) { cfg.KeepAwake = v })
	addBool("force-read-only", "Set force read-only tool annotations",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{ForceReadOnlyAnnotations: &v} },
		func(cfg *config.Config, v bool) { cfg.ForceReadOnlyAnnotations = v })
	addBool("watchdog-reminder", "Enable/disable watchdog reminders on update_plan and long-running exec_command",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{WatchdogReminder: &v} },
		func(cfg *config.Config, v bool) { cfg.WatchdogReminder = v })
	addBool("trust-proxy", "Trust X-Forwarded-For / X-Real-IP headers",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{TrustProxy: &v} },
		func(cfg *config.Config, v bool) { cfg.TrustProxy = v })

	cmd.AddCommand(&cobra.Command{
		Use:   "set-base-path <path>",
		Short: "Set optional reverse-proxy sub-path prefix (empty to clear)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			bp, err := config.NormalizeBasePath(args[0])
			if err != nil {
				return err
			}
			return mutateConfig(c, hub.ConfigPatch{BasePath: &bp}, false, func(cfg *config.Config) error {
				cfg.BasePath = bp
				return nil
			})
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "set-public-url <url>",
		Short: "Set external HTTPS base URL (empty to clear)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			u := strings.TrimSpace(args[0])
			return mutateConfig(c, hub.ConfigPatch{PublicURL: &u}, false, func(cfg *config.Config) error {
				cfg.PublicURL = u
				return nil
			})
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "set-key <secret>",
		Short: "Pin a static Magic Link / Bearer key (empty string clears)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			k := strings.TrimSpace(args[0])
			return mutateConfig(c, hub.ConfigPatch{StaticKey: &k}, false, func(cfg *config.Config) error {
				cfg.Auth.StaticKey = k
				return nil
			})
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "allowed-emails <email1,email2,...>",
		Short: "Set allowed Git commit emails or *@domain patterns (empty string clears)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var list []string
			for _, part := range strings.Split(args[0], ",") {
				p := strings.TrimSpace(part)
				if p != "" {
					list = append(list, p)
				}
			}
			return mutateConfig(c, hub.ConfigPatch{AllowedGitEmails: &list}, false, func(cfg *config.Config) error {
				cfg.Git.AllowedGitEmails = list
				return nil
			})
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "relay <url> [token]",
		Short: "Configure outbound relay server URL and optional token (empty URL clears)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			u := strings.TrimSpace(args[0])
			patch := hub.ConfigPatch{RelayURL: &u}
			var tok *string
			if len(args) == 2 {
				t := strings.TrimSpace(args[1])
				tok = &t
				patch.RelayToken = tok
			} else if u == "" {
				empty := ""
				tok = &empty
				patch.RelayToken = tok
			}
			return mutateConfig(c, patch, true, func(cfg *config.Config) error {
				cfg.Relay.URL = u
				if tok != nil {
					cfg.Relay.Token = *tok
				}
				if u != "" {
					cfg.Tunnel.Provider = config.TunnelProviderRelay
				} else if cfg.Tunnel.Provider == config.TunnelProviderRelay {
					cfg.Tunnel.Provider = ""
				}
				return nil
			})
		},
	})

	var tunnelOpts []string
	tunnelCmd := &cobra.Command{
		Use:   "tunnel <portal|relay|off> [url]",
		Short: "Configure outbound tunnel provider (portal, relay, or off)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			spec := strings.TrimSpace(args[0])
			if len(args) == 2 && strings.TrimSpace(args[1]) != "" {
				spec += "=" + strings.TrimSpace(args[1])
			}
			// Pre-validate spec and options before contacting the hub or disk.
			preview := config.Default()
			if err := tunnel.ApplySpec(preview, spec); err != nil {
				return err
			}
			for _, opt := range tunnelOpts {
				if err := tunnel.ApplyOpt(preview, opt); err != nil {
					return err
				}
			}
			specCopy := spec
			patch := hub.ConfigPatch{
				TunnelSpec: &specCopy,
				TunnelOpts: append([]string(nil), tunnelOpts...),
			}
			return mutateConfig(c, patch, true, func(cfg *config.Config) error {
				if err := tunnel.ApplySpec(cfg, spec); err != nil {
					return err
				}
				for _, opt := range tunnelOpts {
					if err := tunnel.ApplyOpt(cfg, opt); err != nil {
						return err
					}
				}
				return nil
			})
		},
	}
	tunnelCmd.Flags().StringArrayVar(&tunnelOpts, "tunnel-opt", nil, "Provider-specific tunnel option (e.g. portal.service=my-box, portal.monitor=true)")
	_ = tunnelCmd.Flags().MarkHidden("tunnel-opt")
	cmd.AddCommand(tunnelCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "snap-mode <mcp_image|file_only>",
		Short: "Set SnapCompact output mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			mode := strings.TrimSpace(args[0])
			if mode != config.SnapModeMCPImage && mode != config.SnapModeFileOnly {
				return fmt.Errorf("invalid snap mode %q (expected %s or %s)", mode, config.SnapModeMCPImage, config.SnapModeFileOnly)
			}
			return mutateConfig(c, hub.ConfigPatch{SnapMode: &mode}, false, func(cfg *config.Config) error {
				cfg.SnapCompact.Mode = mode
				return nil
			})
		},
	})

	return cmd
}
