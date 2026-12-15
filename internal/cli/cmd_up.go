package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/security"
)

var notableCredentialEnvKeys = []string{
	"GH_CONFIG_DIR",
	"GH_TOKEN",
	"GITHUB_TOKEN",
	"GIT_CONFIG_GLOBAL",
	"GIT_AUTHOR_EMAIL",
	"GIT_SSH_COMMAND",
	"AWS_PROFILE",
	"AWS_CONFIG_FILE",
	"KUBECONFIG",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"DIRENV_DIR",
	"MISE_SHELL",
	"VIRTUAL_ENV",
}

func newUpCmd(flags *cliFlags) *cobra.Command {
	hf := &hubStartFlags{}
	var alias string
	var foreground bool
	var verbose bool

	cmd := &cobra.Command{
		Use:     "up [dir]",
		Short:   "Attach a directory to the profile hub, starting it if needed",
		Long:    "Attach a directory (default: current directory) and its shell environment.\nA running hub keeps its settings. New background hubs prefer saved credentials\nto --key and --relay-token. Press Ctrl+C to detach.\n" + endpointNotice,
		Example: "  webjjonku up\n  webjjonku up ./backend --name api",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			launchCWD, _ := os.Getwd()
			absDir, err := resolveUpDir(args)
			if err != nil {
				return err
			}

			profile, profileSource, configDir, err := resolveProfileAndDir(absDir, flags)
			if err != nil {
				return err
			}

			attachReq := makeUpAttachReq(c.Context(), absDir, alias)

			var fgHub *hub.Hub
			if foreground {
				fgHub, err = startForegroundHub(c, configDir, profile, hf)
				if err != nil {
					return err
				}
				defer func() { _ = fgHub.Close() }()
			}

			spawn := hub.SpawnHubOptions{
				ConfigDir: flags.configDir,
				Profile:   profile,
			}
			if fgHub == nil {
				spawn.ExtraArgs, spawn.ExtraEnv = buildSpawnHubArgs(c, hf)
			}
			sess, err := attachUpSession(c, fgHub, configDir, attachReq, spawn)
			if err != nil {
				return err
			}
			defer func() { _ = sess.Close() }()

			out := c.OutOrStdout()
			response := &cliOutput{w: out}
			banner := upBanner{
				profile:  profile,
				source:   profileSource,
				sess:     sess,
				gitName:  attachReq.GitName,
				gitEmail: attachReq.GitEmail,
				envKeys:  detectNotableEnvKeys(attachReq.Env),
			}
			if flags.json {
				response.err = writeCLIJSON(response, upAttachPayload(banner))
			} else {
				printUpBanner(response, banner)
			}
			if response.err != nil {
				return response.err
			}

			renderer := newLiveRenderer(out, launchCWD, verbose, nil)
			return waitUpSession(c, sess, renderer, flags, response)
		},
	}

	bindHubStartFlags(cmd, hf)
	cmd.Flags().StringVar(&alias, "name", "", "Short workspace alias for this directory (defaults to folder basename)")
	cmd.Flags().BoolVar(&foreground, "foreground", false, "Run the profile Hub in the foreground of this process")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show all raw HTTP access logs including 200 tool calls and health checks")
	return cmd
}

type upBanner struct {
	profile  string
	source   string
	sess     *hub.AttachSession
	gitName  string
	gitEmail string
	envKeys  []string
}

func resolveUpDir(args []string) (string, error) {
	targetDir := ""
	if len(args) == 1 {
		targetDir = args[0]
	} else {
		var err error
		targetDir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
	}
	absDir, err := filepath.Abs(targetDir)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", targetDir, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(absDir); evalErr == nil {
		absDir = resolved
	}
	info, statErr := os.Stat(absDir)
	if statErr != nil || !info.IsDir() {
		return "", fmt.Errorf("directory %q does not exist or is not a directory", absDir)
	}
	return absDir, nil
}

func makeUpAttachReq(ctx context.Context, absDir, alias string) hub.AttachRequest {
	scrubbedEnv := security.ScrubEnv(os.Environ())
	envCtx := gitops.ContextWithEnv(ctx, scrubbedEnv)
	gitName, gitEmail := gitops.EffectiveIdentity(envCtx, absDir)
	return hub.AttachRequest{
		Alias:    strings.TrimSpace(alias),
		Root:     absDir,
		Env:      scrubbedEnv,
		GitName:  gitName,
		GitEmail: gitEmail,
		PID:      os.Getpid(),
	}
}

func startForegroundHub(c *cobra.Command, configDir, profile string, hf *hubStartFlags) (*hub.Hub, error) {
	cfg, err := config.Load(configDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if err := applyHubStartOverrides(cfg, c, hf); err != nil {
		return nil, err
	}
	logger := newCLILogger(c.ErrOrStderr(), zerolog.WarnLevel)
	fgHub, err := hub.Start(c.Context(), hub.Options{
		ConfigDir: configDir,
		Profile:   profile,
		Config:    cfg,
		Version:   Version,
		KeepHub:   hf.keepHub,
		Logger:    &logger,
	})
	if err != nil {
		return nil, fmt.Errorf("start foreground hub: %w", err)
	}
	return fgHub, nil
}

func attachUpSession(c *cobra.Command, fgHub *hub.Hub, configDir string, req hub.AttachRequest, spawn hub.SpawnHubOptions) (*hub.AttachSession, error) {
	if fgHub != nil {
		return hub.Attach(c.Context(), configDir, req)
	}
	return hub.EnsureHubAndAttach(c.Context(), configDir, req, spawn)
}

func upAttachPayload(b upBanner) map[string]any {
	return map[string]any{
		"profile":       b.profile,
		"profileSource": b.source,
		"mountId":       b.sess.MountID,
		"alias":         b.sess.Alias,
		"root":          b.sess.Root,
		"gitName":       b.gitName,
		"gitEmail":      b.gitEmail,
		"detectedEnv":   b.envKeys,
		"status":        b.sess.Status,
	}
}

func waitUpSession(c *cobra.Command, sess *hub.AttachSession, renderer *liveRenderer, flags *cliFlags, response *cliOutput) error {
	onEvent := renderer.eventFunc(flags)
	for {
		select {
		case <-c.Context().Done():
			if !flags.json {
				fmt.Fprintf(response, "\nDetached [%s] (%s).\n", sess.Alias, formatRelativePath(renderer.baseDir, sess.Root))
			}
			return response.err
		case ev, ok := <-sess.Events:
			if !ok {
				return nil
			}
			onEvent(ev)
		case <-sess.Done:
			return nil
		}
	}
}

func newServeCmd(flags *cliFlags) *cobra.Command {
	hf := &hubStartFlags{keepHub: true}
	var roots []string
	var verbose bool

	cmd := &cobra.Command{
		Use:     "serve",
		Short:   "Run the profile hub in the foreground until Ctrl+C",
		Example: "  webjjonku serve --root .",
		RunE: func(c *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			profile, profileSource, configDir, err := resolveProfileAndDir(cwd, flags)
			if err != nil {
				return err
			}
			cfg, err := config.Load(configDir)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if err := applyHubStartOverrides(cfg, c, hf); err != nil {
				return err
			}
			if c.Flags().Changed("root") && len(roots) > 0 {
				cfg.Roots = append([]string(nil), roots...)
				cfg.ActiveRoot = roots[0]
			}

			out := c.OutOrStdout()
			renderer := newLiveRenderer(out, cwd, verbose, nil)
			onEvent := renderer.eventFunc(flags)

			logger := newCLILogger(c.ErrOrStderr(), zerolog.InfoLevel)
			h, err := hub.Start(c.Context(), hub.Options{
				ConfigDir: configDir,
				Profile:   profile,
				Config:    cfg,
				Version:   Version,
				KeepHub:   true,
				Logger:    &logger,
				OnEvent:   onEvent,
			})
			if err != nil {
				return err
			}
			defer func() { _ = h.Close() }()

			st := h.Status()
			response := &cliOutput{w: out}
			renderer.mu.Lock()
			if flags.json {
				response.err = writeCLIJSON(response, st)
			} else {
				printServeBanner(response, profile, profileSource, st)
			}
			renderer.mu.Unlock()
			if response.err != nil {
				return response.err
			}
			return h.Wait()
		},
	}

	cmd.Long = cmd.Short + ".\n" + endpointNotice
	bindHubStartFlags(cmd, hf)
	cmd.Flags().StringSliceVar(&roots, "root", nil, "Workspace root directories to pre-mount")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show all raw HTTP access logs including 200 tool calls and health checks")
	return cmd
}

func (r *liveRenderer) eventFunc(flags *cliFlags) func(hub.Event) {
	if flags.json {
		return func(ev hub.Event) {
			if ev.VerboseOnly && !r.verbose {
				return
			}
			if enc, err := json.Marshal(ev); err == nil {
				r.mu.Lock()
				fmt.Fprintln(r.out, string(enc))
				r.mu.Unlock()
			}
		}
	}
	return r.Render
}

func newInternalHubCmd(flags *cliFlags) *cobra.Command {
	hf := &hubStartFlags{}
	cmd := &cobra.Command{
		Use:    "_hub",
		Hidden: true,
		Short:  "Internal background profile Hub daemon",
		RunE: func(c *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			profile, _, configDir, err := resolveProfileAndDir(cwd, flags)
			if err != nil {
				return err
			}
			cfg, err := config.Load(configDir)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if err := applyHubStartOverrides(cfg, c, hf); err != nil {
				return err
			}

			logger := newCLILogger(c.ErrOrStderr(), zerolog.WarnLevel)
			h, err := hub.Start(c.Context(), hub.Options{
				ConfigDir: configDir,
				Profile:   profile,
				Config:    cfg,
				Version:   Version,
				KeepHub:   hf.keepHub,
				Logger:    &logger,
			})
			if err != nil {
				return err
			}
			defer func() { _ = h.Close() }()
			return h.Wait()
		},
	}
	bindHubStartFlags(cmd, hf)
	return cmd
}

func newCLILogger(w io.Writer, level zerolog.Level) zerolog.Logger {
	return zerolog.New(zerolog.ConsoleWriter{
		Out:        w,
		TimeFormat: time.RFC3339,
	}).With().Timestamp().Logger().Level(level)
}

func buildSpawnHubArgs(cmd *cobra.Command, f *hubStartFlags) (args []string, extraEnv []string) {
	changed := cmd.Flags().Changed
	values := []struct {
		flag  string
		name  string
		value string
	}{
		{"port", "--port", strconv.Itoa(f.port)},
		{"base-path", "--base-path", f.basePath},
		{"public-url", "--public-url", f.publicURL},
		{"relay", "--relay", f.relayURL},
		{"tunnel", "--tunnel", f.tunnelSpec},
	}
	for _, v := range values {
		if changed(v.flag) {
			args = append(args, v.name, v.value)
		}
	}
	for _, opt := range f.tunnelOpts {
		args = append(args, "--tunnel-opt", opt)
	}
	bools := []struct {
		flag string
		name string
		on   bool
	}{
		{"trust-proxy", "--trust-proxy", f.trustProxy},
		{"read-only", "--read-only", f.readOnly},
		{"no-shell", "--no-shell", f.noShell},
		{"no-push", "--no-push", f.noPush},
		{"no-secret-shield", "--no-secret-shield", f.noSecretShield},
		{"keep-hub", "--keep-hub", f.keepHub},
	}
	for _, b := range bools {
		if changed(b.flag) {
			args = append(args, b.name+"="+strconv.FormatBool(b.on))
		}
	}
	// Pass secrets via env rather than argv so they stay out of process listings.
	secrets := []struct {
		flag  string
		name  string
		value string
	}{
		{"key", "WEBJJONKU_KEY=", strings.TrimSpace(f.key)},
		{"relay-token", "WEBJJONKU_RELAY_TOKEN=", strings.TrimSpace(f.relayToken)},
	}
	for _, s := range secrets {
		if changed(s.flag) && s.value != "" {
			extraEnv = append(extraEnv, s.name+s.value)
		}
	}
	return args, extraEnv
}

func detectNotableEnvKeys(env []string) []string {
	present := make(map[string]struct{}, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.TrimSpace(v) != "" {
			present[k] = struct{}{}
		}
	}
	var found []string
	for _, k := range notableCredentialEnvKeys {
		if _, ok := present[k]; ok {
			found = append(found, k)
		}
	}
	sort.Strings(found)
	return found
}

func printUpBanner(w io.Writer, b upBanner) {
	sess := b.sess
	gitName := b.gitName
	gitEmail := b.gitEmail
	envKeys := b.envKeys
	st := sess.Status
	fmt.Fprintf(w, "webjjonku attached!\n")
	fmt.Fprintf(w, "  - Profile:     %s (%s)\n", b.profile, b.source)
	fmt.Fprintf(w, "  - Workspace:   [%s] %s\n", sess.Alias, sess.Root)
	if gitEmail != "" || gitName != "" {
		fmt.Fprintf(w, "  - Git Author:  %s <%s>\n", gitName, gitEmail)
	}
	if st.Config != nil && !config.MatchAllowedGitEmail(gitEmail, st.Config.Git.AllowedGitEmails) {
		reason := "not on this profile's allowlist"
		if strings.TrimSpace(gitEmail) == "" {
			reason = "missing"
		}
		fmt.Fprintf(w, "  ! WARNING:     Git email is %s. Commits will be blocked.\n", reason)
		fmt.Fprintln(w, "                 Set an allowed address with 'git config user.email <email>' or see 'webjjonku config allowed-emails --help'.")
	}
	fmt.Fprint(w, "  - Shell Env:   captured for this workspace")
	if len(envKeys) > 0 {
		fmt.Fprintf(w, " (%s)", strings.Join(envKeys, ", "))
	}
	fmt.Fprintln(w)
	if len(st.Mounts) > 1 {
		aliases := make([]string, 0, len(st.Mounts))
		for _, m := range st.Mounts {
			aliases = append(aliases, m.Alias)
		}
		fmt.Fprintf(w, "  - Hub Mounts:  %d active (%s)\n", len(st.Mounts), strings.Join(aliases, ", "))
	}
	printEndpointLines(w, st)
	fmt.Fprintf(w, "Run `webjjonku up` in another directory to attach more workspaces. Press Ctrl+C to detach.\n")
}

func printServeBanner(w io.Writer, profile, source string, st hub.Status) {
	fmt.Fprintf(w, "webjjonku hub started!\n")
	fmt.Fprintf(w, "  - Profile:     %s (%s)\n", profile, source)
	fmt.Fprintf(w, "  - Config Dir:  %s\n", st.ConfigDir)
	printEndpointLines(w, st)
	fmt.Fprintf(w, "Press Ctrl+C to stop.\n")
}

func printEndpointLines(w io.Writer, st hub.Status) {
	fmt.Fprintf(w, "  - Local Hub:   %s%s\n", st.LocalBaseURL, st.BasePath)
	if st.TunnelProvider == config.TunnelProviderPortal {
		state := st.TunnelState
		if state == "" {
			state = "connecting"
		}
		if st.RelayURL != "" {
			fmt.Fprintf(w, "  - Tunnel:      portal (%s, relay=%s)\n", state, st.RelayURL)
		} else {
			fmt.Fprintf(w, "  - Tunnel:      portal (%s, auto-selecting relay)\n", state)
		}
	} else if st.RelayURL != "" {
		fmt.Fprintf(w, "  - Relay:       %s\n", st.RelayURL)
	}
	fmt.Fprintln(w, endpointNotice)
	if st.MagicURL != "" {
		fmt.Fprintf(w, "  - Magic Link:  %s\n", st.MagicURL)
	}
	if st.MCPURL != "" {
		fmt.Fprintf(w, "  - MCP URL:     %s\n", st.MCPURL)
	}
	if st.Auth.BearerEnabled && st.BearerKey != "" {
		fmt.Fprintf(w, "  - Bearer Key:  %s\n", st.BearerKey)
	}
	if st.Auth.OAuthEnabled && st.ApproveKey != "" {
		fmt.Fprintf(w, "  - OAuth Key:   %s\n", st.ApproveKey)
	}
}
