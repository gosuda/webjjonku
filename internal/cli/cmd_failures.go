package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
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
					return printFailureJSON(w, rec)
				}
				return printFailureDetail(w, rec)
			}

			records, err := loadFailureList(configDir, limit, classStr)
			if err != nil {
				return err
			}
			if flags.json {
				return printFailureJSON(w, records)
			}
			return printFailureList(w, records)
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 25, "Maximum number of failure records to list (1..100)")
	cmd.Flags().StringVar(&classStr, "class", "", "Filter by failure class (panic, tool_internal, relay, auth, runtime)")
	return cmd
}

func loadFailureList(configDir string, limit int, classStr string) ([]failure.Record, error) {
	class := failure.Class(strings.TrimSpace(classStr))
	if class != "" && !failure.ValidClass(class) {
		return nil, fmt.Errorf("invalid failure class %q (valid: panic, tool_internal, relay, auth, runtime)", classStr)
	}
	return failure.LoadRecords(configDir, limit, class)
}

func printFailureJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func printFailureList(w io.Writer, records []failure.Record) error {
	if len(records) == 0 {
		_, err := fmt.Fprintln(w, "No product failures recorded.")
		return err
	}
	for i := range records {
		rec := &records[i]
		scope := cmp.Or(rec.Tool, rec.Component, "-")
		if _, err := fmt.Fprintf(w, "%s  %s\n  %s  %s  %.12s  %s\n",
			rec.ID, rec.Time.Local().Format(time.RFC3339Nano),
			rec.Class, failurePreview(scope, 20), rec.Fingerprint, failurePreview(rec.Error, 100),
		); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, "\nOpen a record: webjjonku failures <id> (use the full ID in the first column)")
	return err
}

func failurePreview(text string, limit int) string {
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	if len(text) > limit && utf8.RuneCountInString(text) > limit {
		return fmt.Sprintf("%.*s...", limit-3, text)
	}
	return text
}

func printFailureDetail(out io.Writer, rec failure.Record) error {
	w := bufio.NewWriter(out)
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
	return w.Flush()
}
