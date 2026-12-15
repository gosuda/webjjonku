package cli

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/licenses"
)

func newLicenseCmd(flags *cliFlags) *cobra.Command {
	var listOnly bool

	cmd := &cobra.Command{
		Use:     "license [module]",
		Aliases: []string{"licenses"},
		Short:   "Display embedded project, Go standard library, and third-party dependency licenses",
		Long:    "Display embedded license notices for webjjonku, the Go standard library (including vendored stdlib packages), and all transitive Go module dependencies.",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			bundle, err := licenses.Load()
			if err != nil {
				return err
			}

			query := ""
			if len(args) == 1 {
				query = strings.TrimSpace(args[0])
			}
			entries := bundle.Filter(query)
			if len(entries) == 0 {
				return fmt.Errorf("no embedded license entry matching %q (run 'webjjonku license --list' to see available components)", query)
			}

			w := &cliOutput{w: c.OutOrStdout()}
			if flags.json {
				payload := struct {
					GoVersion string `json:"go_version"`
					Count     int    `json:"count"`
					Entries   any    `json:"entries"`
				}{
					GoVersion: bundle.GoVersion,
					Count:     len(entries),
					Entries:   entries,
				}
				if listOnly {
					payload.Entries = licenses.Summaries(entries)
				}
				return writeCLIJSON(w, payload)
			}

			if listOnly {
				fmt.Fprintf(w, "Embedded licenses (%s, %d components):\n", bundle.GoVersion, len(entries))
				for _, s := range licenses.Summaries(entries) {
					fmt.Fprintf(w, "%-40s  %-10s  %-13s  %s\n",
						s.Module,
						cmp.Or(s.Version, "-"),
						s.Kind,
						strings.Join(s.Files, ", "),
					)
				}
				return w.err
			}

			fmt.Fprint(w, licenses.RenderText(bundle.GoVersion, entries))
			return w.err
		},
	}

	cmd.Flags().BoolVarP(&listOnly, "list", "l", false, "List embedded licensed components without printing full license texts")
	return cmd
}
