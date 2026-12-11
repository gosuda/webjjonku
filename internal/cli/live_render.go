package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/hub"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"

	diffCardMinRuleWidth    = 64
	maxLiveDiagLines        = 6
	defaultLiveBodyMaxLines = 40
)

var (
	ansiEscapeRE      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	numberedCodeRowRE = regexp.MustCompile(`^(\s*\d+)([:|])(.*)$`)
)

// liveRenderer renders real-time Hub HTTP, tool, and oh-my-pi style file diff
// events to a terminal using zerolog and paths relative to the launch cwd.
type liveRenderer struct {
	mu      sync.Mutex
	out     io.Writer
	baseDir string
	verbose bool
	color   bool
	logger  zerolog.Logger
}

func newLiveRenderer(out io.Writer, baseDir string, verbose bool, colorOverride *bool) *liveRenderer {
	if out == nil {
		out = os.Stdout
	}
	resolvedBase := resolveRenderBaseDir(baseDir)
	useColor := detectTerminalColor(out)
	if colorOverride != nil {
		useColor = *colorOverride
	}

	cw := zerolog.ConsoleWriter{
		Out:        out,
		TimeFormat: "15:04:05",
		NoColor:    !useColor,
	}
	logger := zerolog.New(cw).With().Timestamp().Logger().Level(zerolog.DebugLevel)

	return &liveRenderer{
		out:     out,
		baseDir: resolvedBase,
		verbose: verbose,
		color:   useColor,
		logger:  logger,
	}
}

func resolveRenderBaseDir(dir string) string {
	d := strings.TrimSpace(dir)
	if d == "" {
		if wd, err := os.Getwd(); err == nil {
			d = wd
		}
	}
	if d == "" {
		return ""
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	if eval, err := filepath.EvalSymlinks(d); err == nil {
		d = eval
	}
	return filepath.Clean(d)
}

func detectTerminalColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// formatRelativePath converts an absolute target path into a slash-separated path
// relative to baseDir (either an inner relative path or ../... for siblings).
func formatRelativePath(baseDir, target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if !filepath.IsAbs(target) {
		return filepath.ToSlash(target)
	}
	cleanTarget := filepath.Clean(target)
	if eval, err := filepath.EvalSymlinks(cleanTarget); err == nil {
		cleanTarget = eval
	}
	if baseDir == "" {
		return filepath.ToSlash(cleanTarget)
	}
	rel, err := filepath.Rel(baseDir, cleanTarget)
	if err != nil {
		return filepath.ToSlash(cleanTarget)
	}
	return filepath.ToSlash(rel)
}

// Render writes one Hub event as a structured zerolog line plus optional color diff cards.
func (r *liveRenderer) Render(ev hub.Event) {
	if r == nil {
		return
	}
	if ev.VerboseOnly && !r.verbose {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	lvl := parseZerologLevel(ev.Level)

	switch ev.Kind {
	case "http":
		e := r.logger.WithLevel(lvl).
			Str("method", ev.Method).
			Str("path", ev.Path).
			Int("status", ev.StatusCode).
			Int64("ms", ev.DurationMs)
		if ev.RPCMethod != "" {
			e = e.Str("rpc", ev.RPCMethod)
		}
		if ev.ChatID != "" {
			e = e.Str("chat", ev.ChatID)
		}
		if ev.Error != "" {
			e = e.Str("err", ev.Error)
		}
		e.Msg("http")

	case "tool":
		e := r.logger.WithLevel(lvl).
			Str("name", ev.Tool)
		if ev.ChatID != "" {
			e = e.Str("chat", ev.ChatID)
		}
		if ev.Action != "" {
			e = e.Str("action", ev.Action)
		}
		if target := r.formatEventTarget(ev); target != "" {
			e = e.Str("target", target)
		}
		hasCountMeta := false
		for _, kv := range ev.Meta {
			if kv.Key == "count" || kv.Key == "items" {
				hasCountMeta = true
				break
			}
		}
		if ev.Count > 0 && !hasCountMeta {
			e = e.Int("count", ev.Count)
		}
		if ev.Pattern != "" {
			e = e.Str("pattern", ev.Pattern)
		}
		if ev.Command != "" {
			e = e.Str("cmd", ev.Command)
		}
		for _, kv := range ev.Meta {
			if kv.Key != "" && kv.Value != "" {
				e = e.Str(kv.Key, kv.Value)
			}
		}
		if delta := summarizeDiffDelta(ev.Diffs); delta != "" {
			e = e.Str("delta", delta)
		}
		if ev.ToolStatus != "" {
			e = e.Str("status", ev.ToolStatus)
		}
		e = e.Int64("ms", ev.DurationMs)
		if ev.Error != "" {
			e = e.Str("err", ev.Error)
		}
		e.Msg("tool")

		if len(ev.Entries) > 0 {
			r.renderLiveEntriesLocked(ev.Entries, "  ")
		}
		if ev.Body != nil {
			r.renderLiveBodyLocked(ev.Body)
		}

		for i, fd := range ev.Diffs {
			var diags []string
			if i == len(ev.Diffs)-1 {
				diags = ev.Diagnostics
			}
			r.renderFileDiffLocked(fd, diags)
		}

	case "attach", "detach":
		e := r.logger.WithLevel(lvl)
		if ev.TargetExtra != "" {
			e = e.Str("alias", ev.TargetExtra)
		}
		if ev.TargetPath != "" {
			e = e.Str("path", formatRelativePath(r.baseDir, ev.TargetPath))
		}
		e.Msg(ev.Kind)

	case "relay":
		e := r.logger.WithLevel(lvl)
		if ev.Error != "" {
			e = e.Str("err", ev.Error)
		}
		e.Msg(ev.Summary)

	default:
		e := r.logger.WithLevel(lvl).
			Str("kind", ev.Kind)
		if ev.ChatID != "" {
			e = e.Str("chat", ev.ChatID)
		}
		e.Msg(ev.Summary)
	}
}

func (r *liveRenderer) formatEventTarget(ev hub.Event) string {
	if ev.TargetPath != "" {
		rel := formatRelativePath(r.baseDir, ev.TargetPath)
		if ev.TargetExtra != "" {
			if strings.HasPrefix(ev.TargetExtra, ":") {
				return rel + ev.TargetExtra
			}
			return rel + " (" + ev.TargetExtra + ")"
		}
		return rel
	}
	return ev.TargetExtra
}

func (r *liveRenderer) renderLiveEntriesLocked(entries []hub.LiveEntry, indent string) {
	for i, ent := range entries {
		isLast := i == len(entries)-1
		branch := "├─ "
		cont := "│  "
		if isLast {
			branch = "└─ "
			cont = "   "
		}

		var line strings.Builder
		line.WriteString(r.paint(ansiDim, indent+branch))

		if ent.Badge != "" {
			badgeCode := r.toneColor(ent.Tone)
			if badgeCode == "" {
				badgeCode = ansiBold
			}
			line.WriteString(r.paint(badgeCode, sanitizeTerminalText(ent.Badge)))
			line.WriteString("  ")
		}

		relPath := ""
		if ent.Path != "" {
			relPath = formatRelativePath(r.baseDir, ent.Path)
		}
		labelText := sanitizeTerminalText(ent.Label)

		switch {
		case relPath != "" && labelText == "":
			line.WriteString(r.paint(ansiCyan, relPath))
		case relPath != "" && strings.HasPrefix(labelText, ":"):
			line.WriteString(r.paint(ansiCyan, relPath))
			line.WriteString(r.paint(ansiDim, labelText))
		case relPath != "" && labelText != "":
			line.WriteString(labelText)
			line.WriteByte(' ')
			line.WriteString(r.paint(ansiCyan, relPath))
		case labelText != "":
			if ent.Badge == "" && ent.Tone != "" {
				line.WriteString(r.paint(r.toneColor(ent.Tone), labelText))
			} else {
				line.WriteString(labelText)
			}
		}

		if ent.Detail != "" {
			detailClean := sanitizeTerminalText(ent.Detail)
			detailTone := ansiDim
			switch {
			case strings.Contains(detailClean, "[error:"):
				detailTone = ansiRed
			case strings.Contains(detailClean, "[truncated]"):
				detailTone = ansiYellow
			}
			line.WriteByte(' ')
			line.WriteString(r.paint(detailTone, detailClean))
		}

		fmt.Fprintln(r.out, line.String())

		childIndent := indent + cont
		if len(ent.Snippet) > 0 {
			for _, snip := range ent.Snippet {
				cleanSnip := sanitizeTerminalText(snip)
				fmt.Fprintf(r.out, "%s%s\n", r.paint(ansiDim, childIndent+"  "), r.paint(ansiDim, cleanSnip))
			}
		}
		if len(ent.Children) > 0 {
			r.renderLiveEntriesLocked(ent.Children, childIndent)
		}
	}
}

func (r *liveRenderer) renderLiveBodyLocked(body *hub.LiveBody) {
	if body == nil {
		return
	}

	var plainHeader strings.Builder
	var styledHeader strings.Builder
	plainHeader.WriteString("╭─ ")
	styledHeader.WriteString(r.paint(ansiDim, "╭─ "))

	relTitlePath := ""
	if body.TitlePath != "" {
		relTitlePath = formatRelativePath(r.baseDir, body.TitlePath)
	}
	titleText := sanitizeTerminalText(body.Title)
	titleExtra := sanitizeTerminalText(body.TitleExtra)

	switch {
	case titleText != "" && relTitlePath != "":
		plainHeader.WriteString(titleText + " " + relTitlePath)
		styledHeader.WriteString(r.paint(ansiBold, titleText))
		styledHeader.WriteByte(' ')
		styledHeader.WriteString(r.paint(ansiBold+ansiCyan, relTitlePath))
	case relTitlePath != "":
		plainHeader.WriteString(relTitlePath)
		styledHeader.WriteString(r.paint(ansiBold+ansiCyan, relTitlePath))
	case titleText != "":
		plainHeader.WriteString(titleText)
		styledHeader.WriteString(r.paint(ansiBold+ansiCyan, titleText))
	default:
		plainHeader.WriteString("output")
		styledHeader.WriteString(r.paint(ansiBold+ansiCyan, "output"))
	}

	if titleExtra != "" {
		plainHeader.WriteString(titleExtra)
		styledHeader.WriteString(r.paint(ansiDim, titleExtra))
	}

	if body.Badge != "" {
		badgeClean := sanitizeTerminalText(body.Badge)
		badgePart := " [" + badgeClean + "]"
		plainHeader.WriteString(badgePart)
		badgeTone := r.toneColor(body.BadgeTone)
		if badgeTone == "" {
			badgeTone = ansiYellow
		}
		styledHeader.WriteString(r.paint(badgeTone, badgePart))
	}

	rulePad := diffCardMinRuleWidth - utf8.RuneCountInString(plainHeader.String()) - 1
	if rulePad < 3 {
		rulePad = 3
	}
	fmt.Fprintf(r.out, "%s %s\n", styledHeader.String(), r.paint(ansiDim, strings.Repeat("─", rulePad)))

	lines := body.Lines
	total := body.TotalLines
	if total < len(lines) {
		total = len(lines)
	}
	showCount := len(lines)
	if !r.verbose && showCount > defaultLiveBodyMaxLines {
		showCount = defaultLiveBodyMaxLines
	}

	bar := r.paint(ansiDim, "│")
	for i := 0; i < showCount; i++ {
		raw := sanitizeTerminalText(lines[i])
		switch body.Kind {
		case "code":
			if m := numberedCodeRowRE.FindStringSubmatch(raw); len(m) == 4 {
				fmt.Fprintf(r.out, "%s %s%s\n", bar, r.paint(ansiDim, m[1]+m[2]), m[3])
			} else {
				fmt.Fprintf(r.out, "%s %s\n", bar, raw)
			}
		case "diff":
			switch {
			case strings.HasPrefix(raw, "diff --git "), strings.HasPrefix(raw, "+++ "), strings.HasPrefix(raw, "--- "):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiBold+ansiCyan, raw))
			case strings.HasPrefix(raw, "@@"):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiMagenta, raw))
			case strings.HasPrefix(raw, "+"):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiGreen, raw))
			case strings.HasPrefix(raw, "-"):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiRed, raw))
			default:
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, raw))
			}
		case "tree":
			if strings.HasSuffix(raw, "/") {
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiCyan, raw))
			} else {
				fmt.Fprintf(r.out, "%s %s\n", bar, raw)
			}
		case "exec":
			switch {
			case raw == "(no output)" || raw == "(no new output)" || raw == "---":
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, raw))
			case strings.HasPrefix(raw, "$ "):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiBold+ansiCyan, raw))
			default:
				fmt.Fprintf(r.out, "%s %s\n", bar, raw)
			}
		case "error":
			switch {
			case strings.Contains(raw, "REJECTED") || strings.HasPrefix(raw, "tag mismatch") || strings.HasPrefix(raw, "unseen ") || strings.HasPrefix(raw, "Syntax error"):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiRed, raw))
			case strings.HasPrefix(raw, "Hint:"):
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiYellow, raw))
			case raw == "...":
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, raw))
			default:
				fmt.Fprintf(r.out, "%s %s\n", bar, raw)
			}
		default:
			if strings.HasPrefix(raw, "#") {
				fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiBold+ansiCyan, raw))
			} else {
				fmt.Fprintf(r.out, "%s %s\n", bar, raw)
			}
		}
	}

	if omitted := total - showCount; omitted > 0 {
		hint := fmt.Sprintf("... (+%d more lines)", omitted)
		if !r.verbose && len(lines) > showCount {
			hint = fmt.Sprintf("... (+%d more lines; pass -v for full output)", omitted)
		}
		fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, hint))
	}

	fmt.Fprintf(r.out, "%s\n", r.paint(ansiDim, "╰"+strings.Repeat("─", diffCardMinRuleWidth)))
}

func (r *liveRenderer) toneColor(tone string) string {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "green":
		return ansiGreen
	case "yellow":
		return ansiYellow
	case "red":
		return ansiRed
	case "cyan":
		return ansiCyan
	case "magenta":
		return ansiMagenta
	case "dim":
		return ansiDim
	default:
		return ""
	}
}

func (r *liveRenderer) renderFileDiffLocked(fd hashline.FileDiff, diagnostics []string) {
	rel := formatRelativePath(r.baseDir, fd.AbsPath)
	if rel == "" {
		rel = fd.RelPath
	}

	var plainHeader strings.Builder
	var styledHeader strings.Builder
	plainHeader.WriteString("╭─ ")
	plainHeader.WriteString(rel)
	styledHeader.WriteString(r.paint(ansiDim, "╭─ "))
	styledHeader.WriteString(r.paint(ansiBold+ansiCyan, rel))

	if fd.MoveAbsPath != "" {
		moveRel := formatRelativePath(r.baseDir, fd.MoveAbsPath)
		plainHeader.WriteString(" -> ")
		plainHeader.WriteString(moveRel)
		styledHeader.WriteString(r.paint(ansiDim, " -> "))
		styledHeader.WriteString(r.paint(ansiBold+ansiCyan, moveRel))
	}

	switch {
	case fd.Removed:
		tagPart := " [deleted]"
		if fd.OldTag != "" {
			tagPart = fmt.Sprintf(" [deleted #%s]", fd.OldTag)
		}
		plainHeader.WriteString(tagPart)
		styledHeader.WriteString(r.paint(ansiRed, tagPart))
	case fd.Created:
		tagPart := " [new]"
		if fd.NewTag != "" {
			tagPart = fmt.Sprintf(" [new #%s]", fd.NewTag)
		}
		plainHeader.WriteString(tagPart)
		styledHeader.WriteString(r.paint(ansiGreen, tagPart))
	case fd.OldTag != "" && fd.NewTag != "" && fd.OldTag != fd.NewTag:
		tagPart := fmt.Sprintf(" [#%s -> #%s]", fd.OldTag, fd.NewTag)
		plainHeader.WriteString(tagPart)
		styledHeader.WriteString(r.paint(ansiYellow, tagPart))
	case fd.NewTag != "":
		tagPart := fmt.Sprintf(" [#%s]", fd.NewTag)
		plainHeader.WriteString(tagPart)
		styledHeader.WriteString(r.paint(ansiYellow, tagPart))
	}

	deltaPlain, deltaStyled := r.formatCardDelta(fd.Added, fd.Deleted)
	if deltaPlain != "" {
		plainHeader.WriteByte(' ')
		plainHeader.WriteString(deltaPlain)
		styledHeader.WriteByte(' ')
		styledHeader.WriteString(deltaStyled)
	}

	rulePad := diffCardMinRuleWidth - utf8.RuneCountInString(plainHeader.String()) - 1
	if rulePad < 3 {
		rulePad = 3
	}
	fmt.Fprintf(r.out, "%s %s\n", styledHeader.String(), r.paint(ansiDim, strings.Repeat("─", rulePad)))

	gutterWidth := maxDiffLineDigits(fd.Hunks)
	if gutterWidth < 4 {
		gutterWidth = 4
	}

	bar := r.paint(ansiDim, "│")
	for hi, h := range fd.Hunks {
		if hi > 0 {
			fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, strings.Repeat(" ", gutterWidth)+" ..."))
		}
		if h.Context != "" || len(fd.Hunks) > 1 {
			hunkHdr := fmt.Sprintf("@@ %d", h.StartLine)
			if h.Context != "" {
				hunkHdr += " · " + sanitizeTerminalText(h.Context)
			}
			fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiMagenta, hunkHdr))
		}
		for _, ln := range h.Lines {
			num := ln.NewLine
			if ln.Kind == hashline.DiffDelete {
				num = ln.OldLine
			}
			numStr := fmt.Sprintf("%*d", gutterWidth, num)
			cleanText := sanitizeTerminalText(ln.Text)
			switch ln.Kind {
			case hashline.DiffDelete:
				fmt.Fprintf(r.out, "%s %s %s\n", bar, r.paint(ansiDim, numStr), r.paint(ansiRed, "- "+cleanText))
			case hashline.DiffInsert:
				fmt.Fprintf(r.out, "%s %s %s\n", bar, r.paint(ansiDim, numStr), r.paint(ansiGreen, "+ "+cleanText))
			default:
				fmt.Fprintf(r.out, "%s %s %s\n", bar, r.paint(ansiDim, numStr), r.paint(ansiDim, "  "+cleanText))
			}
		}
	}

	if fd.Truncated > 0 {
		msg := fmt.Sprintf("%s ... (+%d more lines)", strings.Repeat(" ", gutterWidth), fd.Truncated)
		fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, msg))
	}

	if len(diagnostics) > 0 {
		show := min(len(diagnostics), maxLiveDiagLines)
		for i := 0; i < show; i++ {
			diagText := sanitizeTerminalText(diagnostics[i])
			fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiYellow, "! "+diagText))
		}
		if len(diagnostics) > show {
			more := fmt.Sprintf("... (+%d more diagnostics)", len(diagnostics)-show)
			fmt.Fprintf(r.out, "%s %s\n", bar, r.paint(ansiDim, more))
		}
		footer := fmt.Sprintf("╰─ lsp: %d diagnostic(s) ", len(diagnostics))
		footPad := diffCardMinRuleWidth - utf8.RuneCountInString(footer)
		if footPad < 3 {
			footPad = 3
		}
		fmt.Fprintf(r.out, "%s%s\n", r.paint(ansiYellow, footer), r.paint(ansiDim, strings.Repeat("─", footPad)))
		return
	}

	fmt.Fprintf(r.out, "%s\n", r.paint(ansiDim, "╰"+strings.Repeat("─", diffCardMinRuleWidth)))
}

func (r *liveRenderer) formatCardDelta(added, deleted int) (plain, styled string) {
	switch {
	case added > 0 && deleted > 0:
		plain = fmt.Sprintf("(+%d -%d)", added, deleted)
		styled = r.paint(ansiDim, "(") + r.paint(ansiGreen, fmt.Sprintf("+%d", added)) + " " + r.paint(ansiRed, fmt.Sprintf("-%d", deleted)) + r.paint(ansiDim, ")")
	case added > 0:
		plain = fmt.Sprintf("(+%d)", added)
		styled = r.paint(ansiDim, "(") + r.paint(ansiGreen, fmt.Sprintf("+%d", added)) + r.paint(ansiDim, ")")
	case deleted > 0:
		plain = fmt.Sprintf("(-%d)", deleted)
		styled = r.paint(ansiDim, "(") + r.paint(ansiRed, fmt.Sprintf("-%d", deleted)) + r.paint(ansiDim, ")")
	}
	return plain, styled
}

func (r *liveRenderer) paint(code, text string) string {
	if !r.color || code == "" {
		return text
	}
	return code + text + ansiReset
}

func parseZerologLevel(raw string) zerolog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "error":
		return zerolog.ErrorLevel
	case "warn", "warning":
		return zerolog.WarnLevel
	case "debug":
		return zerolog.DebugLevel
	default:
		return zerolog.InfoLevel
	}
}

func summarizeDiffDelta(diffs []hashline.FileDiff) string {
	if len(diffs) == 0 {
		return ""
	}
	added := 0
	deleted := 0
	removedFiles := 0
	movedFiles := 0
	for _, d := range diffs {
		added += d.Added
		deleted += d.Deleted
		if d.Removed {
			removedFiles++
		}
		if d.MoveAbsPath != "" {
			movedFiles++
		}
	}
	var parts []string
	if added > 0 || deleted > 0 {
		parts = append(parts, fmt.Sprintf("+%d -%d", added, deleted))
	}
	if movedFiles > 0 {
		parts = append(parts, fmt.Sprintf("moved=%d", movedFiles))
	}
	if removedFiles > 0 {
		parts = append(parts, fmt.Sprintf("removed=%d", removedFiles))
	}
	return strings.Join(parts, " ")
}

func maxDiffLineDigits(hunks []hashline.DiffHunk) int {
	maxLine := 0
	for _, h := range hunks {
		for _, ln := range h.Lines {
			if ln.OldLine > maxLine {
				maxLine = ln.OldLine
			}
			if ln.NewLine > maxLine {
				maxLine = ln.NewLine
			}
		}
	}
	if maxLine <= 0 {
		return 1
	}
	return len(strconv.Itoa(maxLine))
}

func sanitizeTerminalText(s string) string {
	s = ansiEscapeRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\t", "    ")
	return s
}
