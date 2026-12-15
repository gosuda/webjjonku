package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"gosuda.org/webjjonku/internal/failure"
)

func newFailuresCmd(flags *cliFlags) *cobra.Command {
	var limit int
	var classStr string

	cmd := &cobra.Command{
		Use:   "failures [id]",
		Short: "Inspect bounded internal product failure logs (panics, relay, auth, runtime)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			_, _, configDir, err := resolveProfileAndDir("", flags)
			if err != nil {
				return err
			}
			w := c.OutOrStdout()

			if len(args) == 1 {
				rec, err := failure.LoadByID(configDir, strings.TrimSpace(args[0]))
				if err != nil {
					return err
				}
				if flags.json {
					enc, _ := json.MarshalIndent(rec, "", "  ")
					fmt.Fprintln(w, string(enc))
					return nil
				}
				printFailureDetail(w, rec)
				return nil
			}

			var classFilter failure.Class
			if strings.TrimSpace(classStr) != "" {
				classFilter = failure.Class(strings.TrimSpace(classStr))
				if !failure.ValidClass(classFilter) {
					return fmt.Errorf("invalid failure class %q (valid: panic, tool_internal, relay, auth, runtime)", classStr)
				}
			}

			records, err := failure.LoadRecords(configDir, limit, classFilter)
			if err != nil {
				return err
			}
			if flags.json {
				enc, _ := json.MarshalIndent(records, "", "  ")
				fmt.Fprintln(w, string(enc))
				return nil
			}
			if len(records) == 0 {
				fmt.Fprintln(w, "No product failures recorded.")
				return nil
			}
			for _, rec := range records {
				scope := rec.Component
				if rec.Tool != "" {
					scope = rec.Tool
				}
				if scope == "" {
					scope = "-"
				}
				errLine := strings.ReplaceAll(rec.Error, "\n", " ")
				if len(errLine) > 100 && utf8.RuneCountInString(errLine) > 100 {
					errLine = fmt.Sprintf("%.97s...", errLine)
				}
				if _, err := fmt.Fprintf(w, "%s  %s  %-13s  %-14s  %.12s  %s\n",
					rec.ID,
					rec.Time.Local().Format(time.RFC3339),
					rec.Class,
					scope,
					rec.Fingerprint,
					errLine,
				); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintln(w, "\nOpen a record: webjjonku failures <id> (use the full ID in the first column)")
			return err
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 25, "Maximum number of failure records to list (1..100)")
	cmd.Flags().StringVar(&classStr, "class", "", "Filter by failure class (panic, tool_internal, relay, auth, runtime)")
	return cmd
}

func printFailureDetail(w interface{ Write([]byte) (int, error) }, rec failure.Record) {
	fmt.Fprintf(w, "ID:          %s\n", rec.ID)
	fmt.Fprintf(w, "Time:        %s\n", rec.Time.Format(time.RFC3339Nano))
	fmt.Fprintf(w, "Class:       %s\n", rec.Class)
	if rec.Component != "" {
		fmt.Fprintf(w, "Component:   %s\n", rec.Component)
	}
	if rec.Tool != "" {
		fmt.Fprintf(w, "Tool:        %s\n", rec.Tool)
	}
	if rec.CallID != "" {
		fmt.Fprintf(w, "Call ID:     %s\n", rec.CallID)
	}
	if rec.ChatID != "" {
		fmt.Fprintf(w, "Chat ID:     %s\n", rec.ChatID)
	}
	fmt.Fprintf(w, "Version:     %s (%s/%s)\n", rec.Version, rec.OS, rec.Arch)
	fmt.Fprintf(w, "Fingerprint: %s\n", rec.Fingerprint)
	fmt.Fprintf(w, "Error:       %s\n", rec.Error)
	if rec.Detail != "" {
		fmt.Fprintf(w, "Detail:      %s\n", rec.Detail)
	}
	if rec.Args != "" {
		fmt.Fprintf(w, "Args:        %s\n", rec.Args)
	}
	if len(rec.Stack) > 0 {
		fmt.Fprintln(w, "Stack:")
		for _, f := range rec.Stack {
			fmt.Fprintf(w, "  %s (%s:%d)\n", f.Function, f.File, f.Line)
		}
	}
}
