//go:build !js

// Command webjjonku-gui is the control panel for WebJjonku, in a window or in a browser.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/mattn/go-isatty"

	"gosuda.org/webjjonku/gui/internal/app"
	"gosuda.org/webjjonku/gui/internal/plex"
	"gosuda.org/webjjonku/gui/internal/webserver"
	"gosuda.org/webjjonku/internal/cli"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/update"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var err error
	if len(os.Args) > 1 && os.Args[1] == "_hub" {
		err = cli.Execute(ctx) // a Hub that this program starts is this program again
	} else {
		err = run(ctx, os.Args[1:], os.Stdout, desktop)
	}
	cancel()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

type options struct {
	web, noOpen, version bool
	port                 int
	profile, configDir   string
	language             string
}

func parse(args []string, out io.Writer) (options, error) {
	var o options
	flags := flag.NewFlagSet("webjjonku-gui", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.BoolVar(&o.web, "web", false, "Show the control panel in a browser on this computer instead of a window")
	flags.IntVar(&o.port, "port", 0, "Port for --web (0 picks a free port)")
	flags.BoolVar(&o.noOpen, "no-open", false, "With --web, print the link and do not open a browser")
	flags.StringVar(&o.profile, "profile", "", "First profile to show (fallback: WEBJJONKU_PROFILE, nearest .webjjonku-profile, then default)")
	flags.StringVar(&o.configDir, "config-dir", "", "Base config directory (fallback: WEBJJONKU_CONFIG_DIR, then OS default)")
	flags.StringVar(&o.language, "lang", "", "Language: en or ko (fallback: your last choice, then the language of the computer)")
	flags.BoolVar(&o.version, "version", false, "Print the version")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	switch {
	case flags.NArg() > 0:
		return o, fmt.Errorf("unknown argument %q", flags.Arg(0))
	case o.language != "" && o.language != "en" && o.language != "ko":
		return o, fmt.Errorf("--lang must be en or ko, got %q", o.language)
	case o.port < 0 || o.port > 65535:
		return o, fmt.Errorf("--port must be between 0 and 65535, got %d", o.port)
	case !o.web && (o.port != 0 || o.noOpen):
		return o, errors.New("--port and --no-open need --web")
	}
	return o, nil
}

// loadShellEnv gives a program that a person started from an icon the environment of
// their terminal. Tests replace it.
var loadShellEnv = func() error {
	// If this one is there, a simple shell such as dash writes its last argument into it.
	// That is the end mark of ggui, which then ignores the variables behind it.
	os.Unsetenv("_")
	if err := platform.LoadShellEnv(); err != nil {
		return err
	}
	// ggui leaves out the variables of the desktop session, which are all that begin with
	// XDG_. But the CLI and Git look for their files in this one.
	const configHome = "XDG_CONFIG_HOME"
	if runtime.GOOS == "windows" || os.Getenv(configHome) != "" || fromTerminal() || os.Getenv(platform.ShellEnvVar) != "" {
		return nil
	}
	env, err := platform.ShellEnv(context.Background())
	if err != nil || env[configHome] == "" {
		return err
	}
	return os.Setenv(configHome, env[configHome])
}

// fromTerminal reports whether the environment is already the one of a terminal, by the
// rule of platform.LoadShellEnv.
func fromTerminal() bool {
	term := os.Getenv("TERM")
	return term != "" && term != "dumb" && (isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsTerminal(os.Stderr.Fd()))
}

// run shows the control panel until the person closes it.
func run(ctx context.Context, args []string, out io.Writer, show func(context.Context, *control.Service, app.Options) error) (err error) {
	o, err := parse(args, out)
	if err != nil {
		return err
	}
	if o.version {
		fmt.Fprintf(out, "webjjonku-gui version %s (%s)\n", cli.Version, cli.Commit)
		return nil
	}
	if !o.web {
		if err := loadShellEnv(); err != nil {
			fmt.Fprintln(out, "The environment of your terminal is not available:", err)
		}
	}
	cwd, _ := os.Getwd() // without it, only the flag and the variable choose the profile
	profile, _, err := hub.ResolveProfile(cwd, o.profile)
	if err != nil {
		return err
	}
	updates := update.New(update.Panel, cli.Version)
	updates.Clean()
	service := control.New(control.Options{BaseConfigDir: o.configDir, Version: cli.Version, Updates: &updates})
	defer func() { err = errors.Join(err, service.Close()) }()
	if update.Known(cli.Version) {
		go func() { _ = service.LookForUpdate(ctx) }() // the page Health says why it failed
	}
	if o.web {
		return serve(ctx, service, o, profile, out)
	}
	go service.StartChosen(ctx)
	err = show(ctx, service, app.Options{Lang: o.language, Profile: profile, Owned: service.Owned})
	if ctx.Err() != nil { // the window could not say it
		farewell(out, service.Owned(), o.configDir)
	}
	return err
}

// desktop opens the window. Ctrl+C in the terminal closes it without a question.
func desktop(ctx context.Context, service *control.Service, opts app.Options) error {
	var window *ggui.App
	opts.Quit = func() { window.Quit() }
	window = ggui.New(ggui.Config{
		AppID: "org.gosuda.webjjonku-gui", Title: "WebJjonku", PlacementKey: "main",
		Width: 1180, Height: 860, MinWidth: 380, MinHeight: 480, Resizable: true,
	}, ggui.WithHost(func(h ggui.Host) ggui.Widget {
		sans, code := plex.Fonts(plex.Read)
		ggui.SetDefaultFont(sans)
		ggui.SetDefaultMonoFont(code)
		ggui.SetAppearance(ggui.AppearanceDark)
		return app.Build(h, service, opts)
	}))
	defer context.AfterFunc(ctx, window.Quit)()
	return window.Run()
}

// serve answers a browser until the person presses Ctrl+C.
func serve(ctx context.Context, service *control.Service, o options, profile string, out io.Writer) error {
	door := &doorway{open: platform.OpenURL, snaps: "/var/lib/snapd"}
	defer door.close()
	first := !o.noOpen
	server, err := webserver.Listen(service, webserver.Options{
		Port: o.port, Profile: profile, Language: o.language,
		Announce: func(link string) {
			door.close() // the link before is used
			fmt.Fprintf(out, "Open this link in a browser on this computer. It works once:\n%s\n", link)
			if first {
				first = false
				if err := door.lead(link); err != nil {
					fmt.Fprintln(out, "No browser opened:", err)
				}
			}
		},
	})
	if err != nil {
		return err
	}
	go service.StartChosen(ctx)
	fmt.Fprintln(out, "Press Ctrl+C to stop this program.")
	err = server.Serve(ctx)
	farewell(out, service.Owned(), o.configDir)
	return err
}

// farewell says what ends together with this program, and what stays. The commands in it
// need the same config directory as this program.
func farewell(out io.Writer, owned []api.Owned, configDir string) {
	at := ""
	if configDir != "" {
		at = ` --config-dir "` + configDir + `"`
	}
	for _, o := range owned {
		if len(o.Folders) > 0 {
			fmt.Fprintf(out, "Profile %s: these folders close: %s\n", o.Profile, strings.Join(o.Folders, ", "))
		}
		switch {
		case o.Ends:
			fmt.Fprintf(out, "Profile %s: the Hub stops too, unless a terminal uses it.\n", o.Profile)
		case o.Unsure:
			fmt.Fprintf(out, "Profile %s: the Hub is an older version or does not answer. See if it still runs with: webjjonku status --profile %s%s\n", o.Profile, o.Profile, at)
		default:
			fmt.Fprintf(out, "Profile %s: the Hub keeps running. Stop it with: webjjonku down --profile %s%s\n", o.Profile, o.Profile, at)
		}
	}
}
