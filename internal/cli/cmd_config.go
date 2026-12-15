package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

	cmd.AddCommand(configShowCmd(flags))
	addConfigBoolCmds(cmd, flags)
	addConfigTextCmds(cmd, flags)
	cmd.AddCommand(configRelayCmd(flags))
	cmd.AddCommand(configTunnelCmd(flags))
	cmd.AddCommand(configSnapModeCmd(flags))

	return cmd
}

func configShowCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:     "show",
		Aliases: []string{"get"},
		Short:   "Show current profile configuration",
		RunE: func(c *cobra.Command, args []string) error {
			return runConfigShow(c, flags)
		},
	}
}

func runConfigShow(c *cobra.Command, flags *cliFlags) error {
	_, _, cd, err := resolveProfileAndDir("", flags)
	if err != nil {
		return err
	}

	cfg, err := loadShowConfig(c.Context(), cd)
	if err != nil {
		return err
	}

	return writeCLIJSON(&cliOutput{w: c.OutOrStdout()}, cfg)
}

func loadShowConfig(ctx context.Context, cd string) (*config.Config, error) {
	st, err := hub.QueryStatus(ctx, cd)
	if err == nil && st != nil && st.Config != nil {
		return st.Config, nil
	}
	if err != nil && !errors.Is(err, hub.ErrHubOffline) {
		return nil, err
	}

	cfgPath := filepath.Join(cd, config.ConfigFileName)
	if _, statErr := os.Stat(cfgPath); errors.Is(statErr, os.ErrNotExist) {
		cfg := config.Default()
		if saveErr := config.SaveAtomic(cd, cfg); saveErr != nil {
			return nil, fmt.Errorf("initialize config: %w", saveErr)
		}
		return cfg, nil
	}

	cfg, loadErr := config.Load(cd)
	if loadErr != nil {
		return nil, fmt.Errorf("load config: %w", loadErr)
	}
	return cfg, nil
}

func applyConfigPatch(flags *cliFlags, c *cobra.Command, patch hub.ConfigPatch, restartNote bool, mutator func(*config.Config) error) error {
	_, _, cd, err := resolveProfileAndDir("", flags)
	if err != nil {
		return err
	}

	out := &cliOutput{w: c.OutOrStdout()}
	st, err := hub.SendConfigPatch(c.Context(), cd, patch)
	if err == nil {
		return liveConfigResult(flags, out, st, restartNote)
	}
	if !errors.Is(err, hub.ErrHubOffline) {
		return err
	}

	return offlineConfigResult(flags, cd, out, mutator)
}

func liveConfigResult(flags *cliFlags, out *cliOutput, st *hub.Status, restartNote bool) error {
	if flags.json {
		payload := map[string]any{"ok": true, "mode": "live", "config": st.Config}
		if restartNote {
			payload["restartRequired"] = true
		}
		return writeCLIJSON(out, payload)
	}
	if restartNote {
		fmt.Fprintln(out, "Configuration updated successfully (live hub). Restart the hub ('webjjonku down' then 'webjjonku up') for tunnel changes to take effect.")
	} else {
		fmt.Fprintln(out, "Configuration updated successfully (live hub).")
	}
	return out.err
}

func offlineConfigResult(flags *cliFlags, cd string, out *cliOutput, mutator func(*config.Config) error) error {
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
		return writeCLIJSON(out, map[string]any{"ok": true, "mode": "offline", "config": cfg})
	}
	fmt.Fprintln(out, "Configuration updated successfully (offline).")
	return out.err
}

func configBoolCmd(flags *cliFlags, name, desc string, buildPatch func(bool) hub.ConfigPatch, mutate func(*config.Config, bool)) *cobra.Command {
	return &cobra.Command{
		Use:   fmt.Sprintf("%s <true|false>", name),
		Short: desc,
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			v, err := parseBoolStrict(args[0])
			if err != nil {
				return err
			}
			return applyConfigPatch(flags, c, buildPatch(v), false, func(cfg *config.Config) error {
				mutate(cfg, v)
				return nil
			})
		},
	}
}

func addConfigBoolCmds(cmd *cobra.Command, flags *cliFlags) {
	cmd.AddCommand(configBoolCmd(flags, "read-only", "Set read-only mode",
		func(v bool) hub.ConfigPatch { w := !v; return hub.ConfigPatch{AllowWrite: &w} },
		func(cfg *config.Config, v bool) { cfg.AllowWrite = !v }))
	cmd.AddCommand(configBoolCmd(flags, "shell", "Enable/disable shell execution",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{AllowShell: &v} },
		func(cfg *config.Config, v bool) { cfg.AllowShell = v }))
	cmd.AddCommand(configBoolCmd(flags, "git-push", "Enable/disable git push",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{GitAllowPush: &v} },
		func(cfg *config.Config, v bool) { cfg.Git.AllowPush = v }))
	cmd.AddCommand(configBoolCmd(flags, "secret-shield", "Enable/disable secret shield",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{ShieldSecrets: &v} },
		func(cfg *config.Config, v bool) { cfg.ShieldSecrets = v }))
	cmd.AddCommand(configBoolCmd(flags, "keep-awake", "Enable/disable keep awake",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{KeepAwake: &v} },
		func(cfg *config.Config, v bool) { cfg.KeepAwake = v }))
	cmd.AddCommand(configBoolCmd(flags, "force-read-only", "Set force read-only tool annotations",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{ForceReadOnlyAnnotations: &v} },
		func(cfg *config.Config, v bool) { cfg.ForceReadOnlyAnnotations = v }))
	cmd.AddCommand(configBoolCmd(flags, "watchdog-reminder", "Enable/disable watchdog reminders on update_plan and long-running exec_command",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{WatchdogReminder: &v} },
		func(cfg *config.Config, v bool) { cfg.WatchdogReminder = v }))
	cmd.AddCommand(configBoolCmd(flags, "trust-proxy", "Trust X-Forwarded-For / X-Real-IP headers",
		func(v bool) hub.ConfigPatch { return hub.ConfigPatch{TrustProxy: &v} },
		func(cfg *config.Config, v bool) { cfg.TrustProxy = v }))
}

func addConfigTextCmds(cmd *cobra.Command, flags *cliFlags) {
	cmd.AddCommand(configBasePathCmd(flags))
	cmd.AddCommand(configPublicURLCmd(flags))
	cmd.AddCommand(configStaticKeyCmd(flags))
	cmd.AddCommand(configAllowedEmailsCmd(flags))
}

func configBasePathCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "set-base-path <path>",
		Short: "Set optional reverse-proxy sub-path prefix (empty to clear)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			bp, err := config.NormalizeBasePath(args[0])
			if err != nil {
				return err
			}
			return applyConfigPatch(flags, c, hub.ConfigPatch{BasePath: &bp}, false, func(cfg *config.Config) error {
				cfg.BasePath = bp
				return nil
			})
		},
	}
}

func configPublicURLCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "set-public-url <url>",
		Short: "Set external HTTPS base URL (empty to clear)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			u := strings.TrimSpace(args[0])
			return applyConfigPatch(flags, c, hub.ConfigPatch{PublicURL: &u}, false, func(cfg *config.Config) error {
				cfg.PublicURL = u
				return nil
			})
		},
	}
}

func configStaticKeyCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "set-key <secret>",
		Short: "Pin a static Magic Link / Bearer key (empty string clears)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			k := strings.TrimSpace(args[0])
			return applyConfigPatch(flags, c, hub.ConfigPatch{StaticKey: &k}, false, func(cfg *config.Config) error {
				cfg.Auth.StaticKey = k
				return nil
			})
		},
	}
}

func configAllowedEmailsCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "allowed-emails <email1,email2,...>",
		Short: "Set allowed Git commit emails or *@domain patterns (empty string clears)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var list []string
			for part := range strings.SplitSeq(args[0], ",") {
				p := strings.TrimSpace(part)
				if p != "" {
					list = append(list, p)
				}
			}
			return applyConfigPatch(flags, c, hub.ConfigPatch{AllowedGitEmails: &list}, false, func(cfg *config.Config) error {
				cfg.Git.AllowedGitEmails = list
				return nil
			})
		},
	}
}

func configRelayCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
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
			return applyConfigPatch(flags, c, patch, true, func(cfg *config.Config) error {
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
	}
}

func configTunnelCmd(flags *cliFlags) *cobra.Command {
	var tunnelOpts []string
	cmd := &cobra.Command{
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
			if err := applyTunnelSpec(preview, spec, tunnelOpts); err != nil {
				return err
			}
			specCopy := spec
			patch := hub.ConfigPatch{
				TunnelSpec: &specCopy,
				TunnelOpts: slices.Clone(tunnelOpts),
			}
			return applyConfigPatch(flags, c, patch, true, func(cfg *config.Config) error {
				return applyTunnelSpec(cfg, spec, tunnelOpts)
			})
		},
	}
	cmd.Flags().StringArrayVar(&tunnelOpts, "tunnel-opt", nil, "Provider-specific tunnel option (e.g. portal.service=my-box, portal.monitor=true)")
	_ = cmd.Flags().MarkHidden("tunnel-opt")
	return cmd
}

func applyTunnelSpec(cfg *config.Config, spec string, opts []string) error {
	if err := tunnel.ApplySpec(cfg, spec); err != nil {
		return err
	}
	for _, opt := range opts {
		if err := tunnel.ApplyOpt(cfg, opt); err != nil {
			return err
		}
	}
	return nil
}

func configSnapModeCmd(flags *cliFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "snap-mode <mcp_image|file_only>",
		Short: "Set SnapCompact output mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			mode := strings.TrimSpace(args[0])
			if mode != config.SnapModeMCPImage && mode != config.SnapModeFileOnly {
				return fmt.Errorf("invalid snap mode %q (expected %s or %s)", mode, config.SnapModeMCPImage, config.SnapModeFileOnly)
			}
			return applyConfigPatch(flags, c, hub.ConfigPatch{SnapMode: &mode}, false, func(cfg *config.Config) error {
				cfg.SnapCompact.Mode = mode
				return nil
			})
		},
	}
}
