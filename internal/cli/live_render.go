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
	numberedCodeRowRE = regexp.MustCompile(`^(\s*\d+[:|])(.*)$`)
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
		r.renderHTTPLocked(lvl, ev)
	case "tool":
		r.writeToolEventLocked(lvl, ev)
		r.renderToolExtrasLocked(ev)
	case "attach", "detach":
		r.renderAttachLocked(lvl, ev)
	case "relay":
		r.renderRelayLocked(lvl, ev)
	default:
		r.renderDefaultLocked(lvl, ev)
	}
}

func (r *liveRenderer) renderHTTPLocked(lvl zerolog.Level, ev hub.Event) {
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
}

func (r *liveRenderer) writeToolEventLocked(lvl zerolog.Level, ev hub.Event) {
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
	if ev.Count > 0 && !hasCountOrItemsMeta(ev.Meta) {
		e = e.Int("count", ev.Count)
	}
	if ev.Pattern != "" {
		e = e.Str("pattern", ev.Pattern)
	}
	if ev.Command != "" {
		e = e.Str("cmd", ev.Command)
	}
	e = addToolMetaFields(e, ev.Meta)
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
}

func addToolMetaFields(e *zerolog.Event, meta []hub.LiveKV) *zerolog.Event {
	for _, kv := range meta {
		if kv.Key != "" && kv.Value != "" {
			e = e.Str(kv.Key, kv.Value)
		}
	}
	return e
}

func hasCountOrItemsMeta(meta []hub.LiveKV) bool {
	for _, kv := range meta {
		if kv.Key == "count" || kv.Key == "items" {
			return true
		}
	}
	return false
}

func (r *liveRenderer) renderToolExtrasLocked(ev hub.Event) {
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
}

func (r *liveRenderer) renderAttachLocked(lvl zerolog.Level, ev hub.Event) {
	e := r.logger.WithLevel(lvl)
	if ev.TargetExtra != "" {
		e = e.Str("alias", ev.TargetExtra)
	}
	if ev.TargetPath != "" {
		e = e.Str("path", formatRelativePath(r.baseDir, ev.TargetPath))
	}
	e.Msg(ev.Kind)
}

func (r *liveRenderer) renderRelayLocked(lvl zerolog.Level, ev hub.Event) {
	e := r.logger.WithLevel(lvl)
	if ev.Error != "" {
		e = e.Str("err", ev.Error)
	}
	e.Msg(ev.Summary)
}

func (r *liveRenderer) renderDefaultLocked(lvl zerolog.Level, ev hub.Event) {
	e := r.logger.WithLevel(lvl).
		Str("kind", ev.Kind)
	if ev.ChatID != "" {
		e = e.Str("chat", ev.ChatID)
	}
	e.Msg(ev.Summary)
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
		childIndent := r.writeLiveEntryLocked(ent, indent, i == len(entries)-1)
		r.renderEntryChildrenLocked(ent, childIndent)
	}
}

func (r *liveRenderer) writeLiveEntryLocked(ent hub.LiveEntry, indent string, isLast bool) string {
	branch := "├─ "
	cont := "│  "
	if isLast {
		branch = "└─ "
		cont = "   "
	}
	var line strings.Builder
	line.WriteString(r.paint(ansiDim, indent+branch))
	r.appendEntryBadge(&line, ent)
	relPath := ""
	if ent.Path != "" {
		relPath = formatRelativePath(r.baseDir, ent.Path)
	}
	r.appendEntryLabel(&line, ent, relPath, sanitizeTerminalText(ent.Label))
	r.appendEntryDetail(&line, ent.Detail)
	fmt.Fprintln(r.out, line.String())
	return indent + cont
}

func (r *liveRenderer) appendEntryBadge(line *strings.Builder, ent hub.LiveEntry) {
	if ent.Badge == "" {
		return
	}
	badgeCode := r.toneColor(ent.Tone)
	if badgeCode == "" {
		badgeCode = ansiBold
	}
	line.WriteString(r.paint(badgeCode, sanitizeTerminalText(ent.Badge)))
	line.WriteString("  ")
}

func (r *liveRenderer) appendEntryLabel(line *strings.Builder, ent hub.LiveEntry, relPath, labelText string) {
	if relPath != "" && labelText == "" {
		line.WriteString(r.paint(ansiCyan, relPath))
		return
	}
	if relPath != "" && strings.HasPrefix(labelText, ":") {
		line.WriteString(r.paint(ansiCyan, relPath))
		line.WriteString(r.paint(ansiDim, labelText))
		return
	}
	if relPath != "" && labelText != "" {
		line.WriteString(labelText)
		line.WriteByte(' ')
		line.WriteString(r.paint(ansiCyan, relPath))
		return
	}
	if labelText != "" {
		if ent.Badge == "" && ent.Tone != "" {
			line.WriteString(r.paint(r.toneColor(ent.Tone), labelText))
		} else {
			line.WriteString(labelText)
		}
	}
}

func (r *liveRenderer) appendEntryDetail(line *strings.Builder, detail string) {
	if detail == "" {
		return
	}
	detailClean := sanitizeTerminalText(detail)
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

func (r *liveRenderer) renderEntryChildrenLocked(ent hub.LiveEntry, childIndent string) {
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

type cardHeader struct {
	r          *liveRenderer
	styled     strings.Builder
	plainRunes int
}

func (h *cardHeader) add(code, text string) {
	h.styled.WriteString(h.r.paint(code, text))
	h.plainRunes += utf8.RuneCountInString(text)
}

func (h *cardHeader) writeLocked() {
	const start = "╭─ "
	plainRunes := utf8.RuneCountInString(start) + h.plainRunes
	pad := max(diffCardMinRuleWidth-plainRunes-1, 3)
	fmt.Fprintf(h.r.out, "%s%s %s\n", h.r.paint(ansiDim, start), h.styled.String(), h.r.paint(ansiDim, strings.Repeat("─", pad)))
}

func (h *cardHeader) addDiffTagAndCounts(fd hashline.FileDiff) {
	switch {
	case fd.Removed:
		tagPart := " [deleted]"
		if fd.OldTag != "" {
			tagPart = fmt.Sprintf(" [deleted #%s]", fd.OldTag)
		}
		h.add(ansiRed, tagPart)
	case fd.Created:
		tagPart := " [new]"
		if fd.NewTag != "" {
			tagPart = fmt.Sprintf(" [new #%s]", fd.NewTag)
		}
		h.add(ansiGreen, tagPart)
	case fd.OldTag != "" && fd.NewTag != "" && fd.OldTag != fd.NewTag:
		h.add(ansiYellow, fmt.Sprintf(" [#%s -> #%s]", fd.OldTag, fd.NewTag))
	case fd.NewTag != "":
		h.add(ansiYellow, fmt.Sprintf(" [#%s]", fd.NewTag))
	}

	if fd.Added > 0 || fd.Deleted > 0 {
		h.add("", " ")
		h.add(ansiDim, "(")
		if fd.Added > 0 {
			h.add(ansiGreen, "+"+strconv.Itoa(fd.Added))
		}
		if fd.Added > 0 && fd.Deleted > 0 {
			h.add("", " ")
		}
		if fd.Deleted > 0 {
			h.add(ansiRed, "-"+strconv.Itoa(fd.Deleted))
		}
		h.add(ansiDim, ")")
	}
}

func (r *liveRenderer) writeCardRowLocked(bar, gutter, tone, text string) {
	styled := r.paint(tone, text)
	if gutter != "" {
		fmt.Fprintln(r.out, bar, r.paint(ansiDim, gutter), styled)
		return
	}
	fmt.Fprintln(r.out, bar, styled)
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func (r *liveRenderer) styledBodyLine(kind, raw string) (tone, text string) {
	text = raw
	if !r.color {
		return "", text
	}
	switch kind {
	case "code":
		if m := numberedCodeRowRE.FindStringSubmatch(raw); m != nil {
			text = r.paint(ansiDim, m[1]) + m[2]
		}
	case "diff":
		switch {
		case hasAnyPrefix(raw, "diff --git ", "+++ ", "--- "):
			tone = ansiBold + ansiCyan
		case strings.HasPrefix(raw, "@@"):
			tone = ansiMagenta
		case strings.HasPrefix(raw, "+"):
			tone = ansiGreen
		case strings.HasPrefix(raw, "-"):
			tone = ansiRed
		default:
			tone = ansiDim
		}
	case "tree":
		if strings.HasSuffix(raw, "/") {
			tone = ansiCyan
		}
	default:
		tone = r.textBodyLineTone(kind, raw)
	}
	return tone, text
}

func (r *liveRenderer) textBodyLineTone(kind, raw string) string {
	switch kind {
	case "exec":
		switch raw {
		case "(no output)", "(no new output)", "---":
			return ansiDim
		}
		if strings.HasPrefix(raw, "$ ") {
			return ansiBold + ansiCyan
		}
	case "error":
		switch {
		case strings.Contains(raw, "REJECTED") || hasAnyPrefix(raw, "tag mismatch", "unseen ", "Syntax error"):
			return ansiRed
		case strings.HasPrefix(raw, "Hint:"):
			return ansiYellow
		case raw == "...":
			return ansiDim
		}
	default:
		if strings.HasPrefix(raw, "#") {
			return ansiBold + ansiCyan
		}
	}
	return ""
}

func (r *liveRenderer) renderLiveBodyLocked(body *hub.LiveBody) {
	if body == nil {
		return
	}

	header := cardHeader{r: r}
	title := sanitizeTerminalText(body.Title)
	if rel := formatRelativePath(r.baseDir, body.TitlePath); rel != "" {
		if title != "" {
			header.add(ansiBold, title)
			header.add("", " ")
		}
		title = rel
	}
	if title == "" {
		title = "output"
	}
	header.add(ansiBold+ansiCyan, title)
	if extra := sanitizeTerminalText(body.TitleExtra); extra != "" {
		header.add(ansiDim, extra)
	}
	if body.Badge != "" {
		badgeTone := r.toneColor(body.BadgeTone)
		if badgeTone == "" {
			badgeTone = ansiYellow
		}
		header.add(badgeTone, " ["+sanitizeTerminalText(body.Badge)+"]")
	}
	header.writeLocked()

	lines := body.Lines
	total := max(body.TotalLines, len(lines))
	showCount := len(lines)
	if !r.verbose && showCount > defaultLiveBodyMaxLines {
		showCount = defaultLiveBodyMaxLines
	}

	bar := r.paint(ansiDim, "│")
	for _, line := range lines[:showCount] {
		raw := sanitizeTerminalText(line)
		tone, text := r.styledBodyLine(body.Kind, raw)
		r.writeCardRowLocked(bar, "", tone, text)
	}

	if omitted := total - showCount; omitted > 0 {
		hint := fmt.Sprintf("... (+%d more lines)", omitted)
		if !r.verbose && len(lines) > showCount {
			hint = fmt.Sprintf("... (+%d more lines; pass -v for full output)", omitted)
		}
		r.writeCardRowLocked(bar, "", ansiDim, hint)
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
	r.writeDiffCardHeaderLocked(fd, rel)
	gutterWidth := max(maxDiffLineDigits(fd.Hunks), 4)
	bar := r.paint(ansiDim, "│")
	r.writeDiffHunksLocked(fd, gutterWidth, bar)
	if fd.Truncated > 0 {
		msg := fmt.Sprintf("%s ... (+%d more lines)", strings.Repeat(" ", gutterWidth), fd.Truncated)
		r.writeCardRowLocked(bar, "", ansiDim, msg)
	}
	if len(diagnostics) > 0 {
		r.writeDiffDiagnosticsLocked(diagnostics, bar)
		return
	}
	fmt.Fprintf(r.out, "%s\n", r.paint(ansiDim, "╰"+strings.Repeat("─", diffCardMinRuleWidth)))
}

func (r *liveRenderer) writeDiffCardHeaderLocked(fd hashline.FileDiff, rel string) {
	header := cardHeader{r: r}
	header.add(ansiBold+ansiCyan, rel)
	if fd.MoveAbsPath != "" {
		header.add(ansiDim, " -> ")
		header.add(ansiBold+ansiCyan, formatRelativePath(r.baseDir, fd.MoveAbsPath))
	}
	header.addDiffTagAndCounts(fd)
	header.writeLocked()
}

func (r *liveRenderer) writeDiffHunksLocked(fd hashline.FileDiff, gutterWidth int, bar string) {
	for hi, h := range fd.Hunks {
		if hi > 0 {
			r.writeCardRowLocked(bar, "", ansiDim, strings.Repeat(" ", gutterWidth)+" ...")
		}
		if h.Context != "" || len(fd.Hunks) > 1 {
			hunkHdr := fmt.Sprintf("@@ %d", h.StartLine)
			if h.Context != "" {
				hunkHdr += " · " + sanitizeTerminalText(h.Context)
			}
			r.writeCardRowLocked(bar, "", ansiMagenta, hunkHdr)
		}
		r.writeDiffHunkLinesLocked(h, gutterWidth, bar)
	}
}

func (r *liveRenderer) writeDiffHunkLinesLocked(h hashline.DiffHunk, gutterWidth int, bar string) {
	for _, ln := range h.Lines {
		num, tone, sign := ln.NewLine, ansiDim, "  "
		switch ln.Kind {
		case hashline.DiffDelete:
			num, tone, sign = ln.OldLine, ansiRed, "- "
		case hashline.DiffInsert:
			tone, sign = ansiGreen, "+ "
		}
		gutter := fmt.Sprintf("%*d", gutterWidth, num)
		r.writeCardRowLocked(bar, gutter, tone, sign+sanitizeTerminalText(ln.Text))
	}
}

func (r *liveRenderer) writeDiffDiagnosticsLocked(diagnostics []string, bar string) {
	show := min(len(diagnostics), maxLiveDiagLines)
	for i := range show {
		diagText := sanitizeTerminalText(diagnostics[i])
		r.writeCardRowLocked(bar, "", ansiYellow, "! "+diagText)
	}
	if len(diagnostics) > show {
		more := fmt.Sprintf("... (+%d more diagnostics)", len(diagnostics)-show)
		r.writeCardRowLocked(bar, "", ansiDim, more)
	}
	footer := fmt.Sprintf("╰─ lsp: %d diagnostic(s) ", len(diagnostics))
	footPad := max(diffCardMinRuleWidth-utf8.RuneCountInString(footer), 3)
	fmt.Fprintf(r.out, "%s%s\n", r.paint(ansiYellow, footer), r.paint(ansiDim, strings.Repeat("─", footPad)))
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
