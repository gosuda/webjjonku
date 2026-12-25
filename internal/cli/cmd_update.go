package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/control"
	"gosuda.org/webjjonku/internal/update"
)

// newUpdater returns the updater of this program. Tests give it another page and file.
var newUpdater = func() update.Updater { return update.New(update.CLI, Version) }

func newUpdateCmd(flags *cliFlags) *cobra.Command {
	var checkOnly bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Install the newest version of this program",
		Long: "Install the newest version of this program from the official releases on GitHub.\n" +
			"The download must match the published SHA-256 checksum. A hub that runs keeps its version until you restart it.",
		Example: "  webjjonku update --check   # Only show the newest version.",
		RunE: func(c *cobra.Command, _ []string) error {
			return runUpdate(c, flags, checkOnly)
		},
	}
	cmd.Flags().BoolVar(&checkOnly, "check", false, "Show the newest version and install nothing")
	return cmd
}

func runUpdate(c *cobra.Command, flags *cliFlags, checkOnly bool) error {
	ctx, u := c.Context(), newUpdater()
	found, err := u.Check(ctx)
	if err != nil {
		return err
	}
	var file string
	next := u.Version
	if !checkOnly {
		if err := installable(u, found); err != nil {
			return err
		}
		if found.File {
			if !flags.json {
				fmt.Fprintf(c.ErrOrStderr(), "Downloading webjjonku %s...\n", found.Latest)
			}
			if file, err = u.Install(ctx, found.Latest); err != nil {
				return withRights(err)
			}
			next = found.Latest
		}
	}
	restart, err := outdatedHubs(ctx, flags.configDir, next)
	if err != nil {
		return err
	}

	out := &cliOutput{w: c.OutOrStdout()}
	if flags.json {
		return writeCLIJSON(out, map[string]any{
			"current":         u.Version,
			"latest":          found.Latest,
			"updateAvailable": found.File,
			"updated":         file != "",
			"path":            file,
			"restart":         restart,
		})
	}
	switch {
	case file != "":
		fmt.Fprintf(out, "Updated from %s to %s: %s\n", u.Version, found.Latest, file)
	case found.Newer:
		fmt.Fprintf(out, "This version:   %s\nNewest version: %s\n", u.Version, found.Latest)
		if found.File {
			fmt.Fprintln(out, "Run 'webjjonku update' to install it.")
		} else {
			fmt.Fprintf(out, "It has no file for %s/%s. See %s\n", runtime.GOOS, runtime.GOARCH, u.About(found.Latest))
		}
	case !update.Known(u.Version):
		fmt.Fprintf(out, "This program does not know its version. The newest version is %s: %s\n", found.Latest, u.About(found.Latest))
	default:
		fmt.Fprintf(out, "No newer version. This program is %s, and the newest version is %s.\n", u.Version, found.Latest)
	}
	if len(restart) > 0 {
		fmt.Fprintln(out, "These hubs still run an older version. Stop each one, and then start it again with 'webjjonku up':")
		for _, profile := range restart {
			fmt.Fprintf(out, "  webjjonku down --profile %s\n", profile)
		}
	}
	return out.err
}

// installable explains why there is nothing to install although the person asked for it.
func installable(u update.Updater, found update.Found) error {
	switch {
	case !update.Known(u.Version):
		return fmt.Errorf("this program does not know its version, so it cannot tell whether %s is newer: %s", found.Latest, u.About(found.Latest))
	case found.Newer && !found.File:
		return fmt.Errorf("%s has no file for %s/%s: %s", found.Latest, runtime.GOOS, runtime.GOARCH, u.About(found.Latest))
	}
	return nil
}

// withRights says how a person gets the right to replace the program.
func withRights(err error) error {
	if !errors.Is(err, update.ErrFolder) {
		return err
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("%w\nOpen a terminal as administrator, and run 'webjjonku update' there.", err)
	}
	return fmt.Errorf("%w\nRun the command again with sudo.", err)
}

// outdatedHubs returns the profiles whose running hub is older than a version.
func outdatedHubs(ctx context.Context, configDir, version string) ([]string, error) {
	s := control.New(control.Options{BaseConfigDir: configDir, Version: version})
	defer s.Close()
	st, err := s.State(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("look for running hubs: %w", err)
	}
	profiles := []string{}
	for _, p := range st.Profiles {
		if p.Outdated {
			profiles = append(profiles, p.Name)
		}
	}
	return profiles, nil
}
