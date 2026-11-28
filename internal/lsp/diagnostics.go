package lsp

import (
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var diagLocationPrefixRe = regexp.MustCompile(`^.*?:\d+:\d+\s+`)

// FormatDiagnostic renders d in the canonical ledger format:
// <relPath>:<line1>:<col1> [<severity>] [<source>] <message> (<code>)
// Empty source or code components are omitted.
func FormatDiagnostic(d Diagnostic, relPath string) string {
	path := relPath
	if path == "" {
		path = d.RelPath
	}
	if path == "" {
		path = d.FilePath
	}
	line := d.Line
	if line < 1 {
		line = 1
	}
	col := d.Column
	if col < 1 {
		col = 1
	}
	msg := normalizeDiagMessage(d.Message)

	var b strings.Builder
	fmt.Fprintf(&b, "%s:%d:%d [%s]", path, line, col, d.Severity.String())
	if src := strings.TrimSpace(d.Source); src != "" {
		fmt.Fprintf(&b, " [%s]", src)
	}
	if msg != "" {
		b.WriteByte(' ')
		b.WriteString(msg)
	}
	if code := strings.TrimSpace(d.Code); code != "" {
		fmt.Fprintf(&b, " (%s)", code)
	}
	return b.String()
}

// DiagnosticIdentity strips the leading location prefix (<path>:<line>:<col> )
// from a formatted diagnostic so line shifts do not re-trigger known issues.
func DiagnosticIdentity(formatted string) string {
	return diagLocationPrefixRe.ReplaceAllString(formatted, "")
}

// DiagnosticsLedger tracks seen diagnostic identities per file so post-edit
// checks report only newly introduced diagnostics, while clearing the file
// entry when all diagnostics resolve so re-introduced errors are reported again.
type DiagnosticsLedger struct {
	mu   sync.Mutex                     // guards seen
	seen map[string]map[string]struct{} // cleanAbsPath -> set of normalized identities
}

// NewDiagnosticsLedger returns an empty, thread-safe DiagnosticsLedger.
func NewDiagnosticsLedger() *DiagnosticsLedger {
	return &DiagnosticsLedger{
		seen: make(map[string]map[string]struct{}),
	}
}

// Filter returns only fresh diagnostics for absPath that were not present in
// the previous snapshot, sorted by severity, line, column, and message, and
// capped to MaxInlineDiagnostics.
func (l *DiagnosticsLedger) Filter(absPath, relPath string, diags []Diagnostic) []Diagnostic {
	key := filepath.Clean(absPath)

	current := make(map[string]struct{}, len(diags))
	type keyedDiag struct {
		diag Diagnostic
		id   string
	}
	entries := make([]keyedDiag, 0, len(diags))
	for _, d := range diags {
		if d.RelPath == "" && relPath != "" {
			d.RelPath = relPath
		}
		if d.FilePath == "" {
			d.FilePath = key
		}
		if d.Severity == 0 {
			d.Severity = SeverityError
		}
		id := DiagnosticIdentity(FormatDiagnostic(d, relPath))
		current[id] = struct{}{}
		entries = append(entries, keyedDiag{diag: d, id: id})
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(current) == 0 {
		delete(l.seen, key)
		return nil
	}

	prev := l.seen[key]
	emitted := make(map[string]struct{}, len(entries))
	fresh := make([]Diagnostic, 0, len(entries))
	for _, entry := range entries {
		if _, alreadySeen := prev[entry.id]; alreadySeen {
			continue
		}
		if _, dup := emitted[entry.id]; dup {
			continue
		}
		emitted[entry.id] = struct{}{}
		fresh = append(fresh, entry.diag)
	}
	l.seen[key] = current

	SortDiagnostics(fresh)
	if len(fresh) > MaxInlineDiagnostics {
		fresh = fresh[:MaxInlineDiagnostics]
	}
	return fresh
}

// Reset removes tracked diagnostic state for absPath.
func (l *DiagnosticsLedger) Reset(absPath string) {
	key := filepath.Clean(absPath)
	l.mu.Lock()
	delete(l.seen, key)
	l.mu.Unlock()
}

// Clear removes tracked diagnostic state for all files.
func (l *DiagnosticsLedger) Clear() {
	l.mu.Lock()
	clear(l.seen)
	l.mu.Unlock()
}

// SortDiagnostics orders diagnostics by severity (1=error..4=hint), line, column, and message.
func SortDiagnostics(diags []Diagnostic) {
	sort.SliceStable(diags, func(i, j int) bool {
		si := effectiveSeverity(diags[i].Severity)
		sj := effectiveSeverity(diags[j].Severity)
		if si != sj {
			return si < sj
		}
		if diags[i].Line != diags[j].Line {
			return diags[i].Line < diags[j].Line
		}
		if diags[i].Column != diags[j].Column {
			return diags[i].Column < diags[j].Column
		}
		return diags[i].Message < diags[j].Message
	})
}

func effectiveSeverity(s DiagnosticSeverity) DiagnosticSeverity {
	if s < SeverityError || s > SeverityHint {
		return SeverityError
	}
	return s
}

// ParseGoDiagnostics runs stdlib go/parser on Go source content for 0ms syntax
// diagnostics without requiring gopls on PATH.
func ParseGoDiagnostics(absPath, relPath, content string) []Diagnostic {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, absPath, content, parser.AllErrors)
	if err == nil {
		return nil
	}

	var errList scanner.ErrorList
	if errors.As(err, &errList) {
		out := make([]Diagnostic, 0, len(errList))
		for _, item := range errList {
			line := item.Pos.Line
			if line < 1 {
				line = 1
			}
			col := item.Pos.Column
			if col < 1 {
				col = 1
			}
			out = append(out, Diagnostic{
				FilePath: absPath,
				RelPath:  relPath,
				Line:     line,
				Column:   col,
				Severity: SeverityError,
				Source:   "go/parser",
				Message:  normalizeDiagMessage(item.Msg),
			})
		}
		SortDiagnostics(out)
		return out
	}

	return []Diagnostic{
		{
			FilePath: absPath,
			RelPath:  relPath,
			Line:     1,
			Column:   1,
			Severity: SeverityError,
			Source:   "go/parser",
			Message:  normalizeDiagMessage(err.Error()),
		},
	}
}

// MergeDiagnostics combines Go parser syntax diagnostics with LSP diagnostics,
// deduplicating matching line+message reports while preferring LSP entries.
func MergeDiagnostics(goDiags, lspDiags []Diagnostic, relPath string) []Diagnostic {
	type dedupKey struct {
		line int
		msg  string
	}
	seen := make(map[dedupKey]struct{}, len(lspDiags)+len(goDiags))
	merged := make([]Diagnostic, 0, len(lspDiags)+len(goDiags))

	add := func(d Diagnostic) {
		if d.RelPath == "" && relPath != "" {
			d.RelPath = relPath
		}
		if d.Severity == 0 {
			d.Severity = SeverityError
		}
		d.Message = normalizeDiagMessage(d.Message)
		k := dedupKey{line: d.Line, msg: d.Message}
		if _, exists := seen[k]; exists {
			return
		}
		seen[k] = struct{}{}
		merged = append(merged, d)
	}

	for _, d := range lspDiags {
		add(d)
	}
	for _, d := range goDiags {
		add(d)
	}

	SortDiagnostics(merged)
	return merged
}

func normalizeDiagMessage(msg string) string {
	msg = strings.ReplaceAll(msg, "\r\n", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	msg = strings.ReplaceAll(msg, "\r", " ")
	return strings.TrimSpace(msg)
}
