package mcpserver

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
)

const (
	// IPC frame safety cap for live body content (renderer defaults to 40 lines,
	// full body in -v up to this safety ceiling so IPC frames stay well below 4 MiB).
	maxLiveBodyLines     = 500
	maxLiveBodyBytes     = 128 * 1024
	maxLiveSnippetRunes  = 140
	batchReadPreviewLine = 8
	batchGrepPreviewLine = 4
)

var gitCommitHashRE = regexp.MustCompile(`\[[^\]]+\s+([0-9a-f]{7,40})\]`)

// LiveKV is an ordered key-value pair rendered on the zerolog tool summary line.
type LiveKV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// LiveEntry represents one tree row rendered under a live tool event
// (matched files, batch items, git status entries, plan steps, LSP locations, etc.).
type LiveEntry struct {
	Badge    string      `json:"badge,omitempty"`
	Tone     string      `json:"tone,omitempty"`
	Path     string      `json:"path,omitempty"`
	Label    string      `json:"label,omitempty"`
	Detail   string      `json:"detail,omitempty"`
	Snippet  []string    `json:"snippet,omitempty"`
	Children []LiveEntry `json:"children,omitempty"`
}

// LiveBody represents an oh-my-pi style boxed content preview under a live tool event.
type LiveBody struct {
	Title      string   `json:"title,omitempty"`
	TitlePath  string   `json:"titlePath,omitempty"`
	TitleExtra string   `json:"titleExtra,omitempty"`
	Badge      string   `json:"badge,omitempty"`
	BadgeTone  string   `json:"badgeTone,omitempty"`
	Kind       string   `json:"kind,omitempty"` // "code", "diff", "exec", "tree", "text"
	Lines      []string `json:"lines,omitempty"`
	TotalLines int      `json:"totalLines,omitempty"`
}

// ToolLiveEvent carries rich, secret-redacted real-time tool execution details
// (file lists, boxed content previews, Myers file diffs, and inline LSP diagnostics)
// for terminal streaming.
type ToolLiveEvent struct {
	Time        time.Time
	CallID      string
	ChatID      string
	Tool        string
	Status      string
	DurationMs  int64
	Workspace   string
	TargetPath  string
	TargetExtra string
	Command     string
	Pattern     string
	Action      string
	Count       int
	Error       string
	Meta        []LiveKV
	Entries     []LiveEntry
	Body        *LiveBody
	Diagnostics []string
	Diffs       []hashline.FileDiff
}

type liveEventBuilder struct {
	ToolLiveEvent
	runtime       *Runtime
	shieldSecrets bool
	args          map[string]any
	outcome       *tools.ToolOutcome
}

func (ev *liveEventBuilder) maskText(s string) string {
	if !ev.shieldSecrets || s == "" {
		return s
	}
	if ev.runtime != nil && ev.runtime.vault != nil {
		m, _ := ev.runtime.vault.MaskString(s)
		return m
	}
	m, _ := secretshield.MaskString(s)
	return m
}

func (ev *liveEventBuilder) maskForPath(filePath, s string) string {
	if !ev.shieldSecrets || s == "" {
		return s
	}
	if ev.runtime != nil && ev.runtime.vault != nil {
		m, _ := ev.runtime.vault.MaskStringForPath(filePath, s)
		return m
	}
	m, _ := secretshield.MaskStringForPath(filePath, s)
	return m
}

func (ev *liveEventBuilder) resolvePath(raw string) (absPath, extra string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "artifact://") {
		return "", raw
	}
	base, sel := splitReadSelector(raw)
	if ev.runtime.workspace != nil {
		if resolved, err := ev.runtime.workspace.ResolvePathFor(ev.ChatID, base); err == nil && resolved.AbsPath != "" {
			return resolved.AbsPath, sel
		}
	}
	if filepath.IsAbs(base) {
		return filepath.Clean(base), sel
	}
	if ev.Workspace != "" {
		return filepath.Clean(filepath.Join(ev.Workspace, base)), sel
	}
	return "", raw
}

func (ev *liveEventBuilder) addMeta(k, v string) {
	if k == "" || v == "" {
		return
	}
	ev.Meta = append(ev.Meta, LiveKV{Key: k, Value: ev.maskText(v)})
}

var liveToolCards = map[string]func(*liveEventBuilder){
	"read_file":          (*liveEventBuilder).populateReadFile,
	"batch_read":         (*liveEventBuilder).populateBatchRead,
	"write_file":         (*liveEventBuilder).populateWriteFile,
	"edit":               (*liveEventBuilder).populateEdit,
	"grep":               (*liveEventBuilder).populateGrep,
	"glob":               (*liveEventBuilder).populateGlob,
	"list_directory":     (*liveEventBuilder).populateListDir,
	"tree":               (*liveEventBuilder).populateTree,
	"exec_command":       (*liveEventBuilder).populateExec,
	"write_stdin":        (*liveEventBuilder).populateWriteStdin,
	"git_status":         (*liveEventBuilder).populateGitStatus,
	"git_log":            (*liveEventBuilder).populateGitLog,
	"show_diff":          (*liveEventBuilder).populateShowDiff,
	"git_commit":         (*liveEventBuilder).populateGitCommit,
	"git_push":           (*liveEventBuilder).populateGitPush,
	"lsp":                (*liveEventBuilder).populateLSP,
	"remember":           (*liveEventBuilder).populateMemoryNote,
	"update_memory_note": (*liveEventBuilder).populateMemoryNote,
	"forget_memory_note": (*liveEventBuilder).populateMemoryNote,
	"recall":             (*liveEventBuilder).populateWorkspaceLines,
	"get_environment":    (*liveEventBuilder).populateWorkspaceLines,
	"update_plan":        (*liveEventBuilder).populateUpdatePlan,
	"session_handoff":    (*liveEventBuilder).populateWorkspaceText,
	"get_agent_brief":    (*liveEventBuilder).populateWorkspaceText,
	"get_project_doc":    (*liveEventBuilder).populateWorkspaceText,
	"list_projects":      (*liveEventBuilder).populateListProjects,
	"set_project_root":   (*liveEventBuilder).populateProjectSelection,
	"skills_list":        (*liveEventBuilder).populateSkillsList,
	"skills_read":        (*liveEventBuilder).populateSkillsRead,
	"view_image":         (*liveEventBuilder).populateViewImage,
	"pack_to_frames":     (*liveEventBuilder).populatePackToFrames,
	"clock_curr_time":    (*liveEventBuilder).populateClock,
}

func (ev *liveEventBuilder) render(errField string, diagLines []string) ToolLiveEvent {
	outcome := ev.outcome
	ev.Error = ev.maskText(firstLineCompact(errField, 140))

	if wsArg, ok := ev.args["workspace"].(string); ok && strings.TrimSpace(wsArg) != "" && ev.runtime.workspace != nil {
		if resolved, err := ev.runtime.workspace.ResolvePathFor(ev.ChatID, strings.TrimSpace(wsArg)); err == nil && resolved.Root != "" {
			ev.Workspace = resolved.Root
		}
	}

	if populate := liveToolCards[ev.Tool]; populate != nil {
		populate(ev)
	} else if !outcome.IsError && strings.TrimSpace(outcome.Text) != "" {
		ev.textBody(ev.Tool, ev.TargetPath, " (%d lines)")
	}

	if outcome.IsError && ev.Body == nil && strings.TrimSpace(outcome.Text) != "" {
		ev.errorBody()
	}
	if len(diagLines) > 0 {
		ev.Diagnostics = make([]string, len(diagLines))
		for i, line := range diagLines {
			ev.Diagnostics[i] = ev.maskText(line)
		}
	}
	if len(outcome.Diffs) > 0 {
		ev.copyDiffs()
	}
	return ev.ToolLiveEvent
}

func (ev *liveEventBuilder) errorBody() {
	masked := ev.maskForPath(ev.TargetPath, ev.outcome.Text)
	lines, total := capLiveLines(splitRawLines(masked))
	if total <= 1 && len(masked) <= 120 {
		return
	}
	extra := ev.TargetExtra
	if extra != "" && !strings.HasPrefix(extra, ":") && !strings.HasPrefix(extra, " ") {
		extra = " (" + extra + ")"
	}
	ev.Body = &LiveBody{
		Title:      ev.Tool + " error",
		TitlePath:  ev.TargetPath,
		TitleExtra: extra,
		Badge:      "error",
		BadgeTone:  "red",
		Kind:       "error",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) copyDiffs() {
	ev.Diffs = make([]hashline.FileDiff, len(ev.outcome.Diffs))
	for i, d := range ev.outcome.Diffs {
		ev.Diffs[i] = d
		if len(d.Hunks) == 0 {
			continue
		}
		path := d.AbsPath
		if path == "" {
			path = d.RelPath
		}
		hunks := make([]hashline.DiffHunk, len(d.Hunks))
		ev.Diffs[i].Hunks = hunks
		for j, h := range d.Hunks {
			hunks[j] = h
			hunks[j].Context = ev.maskForPath(path, h.Context)
			if len(h.Lines) == 0 {
				continue
			}
			lines := make([]hashline.DiffLine, len(h.Lines))
			hunks[j].Lines = lines
			for k, line := range h.Lines {
				line.Text = ev.maskForPath(path, line.Text)
				lines[k] = line
			}
		}
	}
}

func (ev *liveEventBuilder) populateWriteFile() {
	ev.setTargetPath("")
	if ev.outcome.IsError {
		return
	}
	if len(ev.outcome.Diffs) > 0 {
		d := &ev.outcome.Diffs[0]
		if d.AbsPath != "" {
			ev.TargetPath = d.AbsPath
		}
		if d.Created {
			ev.addMeta("mode", "new")
		} else {
			ev.addMeta("mode", "overwrite")
		}
	}
	if len(ev.outcome.ModifiedFiles) > 0 {
		content := ev.outcome.ModifiedFiles[0].Content
		ev.addMeta("lines", strconv.Itoa(len(splitRawLines(content))))
		ev.addMeta("bytes", formatHumanBytes(int64(len(content))))
	}
}

func editTarget(d *hashline.FileDiff) string {
	if d.MoveAbsPath != "" {
		return d.MoveAbsPath
	}
	return d.AbsPath
}

func (ev *liveEventBuilder) populateEdit() {
	diffs := ev.outcome.Diffs
	if len(diffs) > 0 {
		ev.TargetPath = editTarget(&diffs[0])
		if len(diffs) > 1 {
			ev.Count = len(diffs)
			ev.TargetExtra = fmt.Sprintf("+%d files", len(diffs)-1)
			ev.Entries = make([]LiveEntry, len(diffs))
			for i := range diffs {
				ev.Entries[i] = LiveEntry{Path: editTarget(&diffs[i]), Detail: formatEditEntryDetail(diffs[i])}
			}
		}
	} else {
		rawInput, _ := ev.args["input"].(string)
		if path := extractFirstPatchHeaderPath(rawInput); path != "" {
			ev.TargetPath, _ = ev.resolvePath(path)
		}
		if !ev.outcome.IsError && strings.TrimSpace(ev.outcome.Text) != "" {
			ev.Entries = append(ev.Entries, LiveEntry{
				Badge: "noop",
				Tone:  "dim",
				Label: ev.maskText(firstLineCompact(ev.outcome.Text, 140)),
			})
		}
	}
	ev.addEditNotices()
}

func (ev *liveEventBuilder) addEditNotices() {
	if !ev.outcome.IsError {
		for _, ln := range splitNonEmptyLines(ev.outcome.Text) {
			if detail, ok := strings.CutPrefix(strings.TrimSpace(ln), "- "); ok && strings.HasPrefix(detail, "dropped ") {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "drop",
					Tone:  "yellow",
					Label: ev.maskText(truncateRunes(detail, 140)),
				})
			}
		}
	}
	if len(ev.outcome.Warnings) == 0 {
		return
	}
	ev.addMeta("warn", strconv.Itoa(len(ev.outcome.Warnings)))
	for _, w := range ev.outcome.Warnings {
		if strings.Contains(w, "BOUNDARY WARNING") {
			ev.Entries = append(ev.Entries, LiveEntry{
				Badge: "warn",
				Tone:  "yellow",
				Label: ev.maskText(truncateRunes(w, 140)),
			})
		}
	}
}

func (ev *liveEventBuilder) textBody(title, path, lineFormat string) {
	lines, total := capLiveLines(splitRawLines(ev.maskText(ev.outcome.Text)))
	ev.addMeta("lines", strconv.Itoa(total))
	ev.Body = &LiveBody{
		Title:      title,
		TitlePath:  path,
		TitleExtra: fmt.Sprintf(lineFormat, total),
		Kind:       "text",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) populateViewImage() {
	ev.setTargetPath("")
	im, ok := ev.outcome.LiveMeta.(tools.ImageLiveMeta)
	if !ok {
		return
	}
	if im.AbsPath != "" {
		ev.TargetPath = im.AbsPath
	}
	size := fmt.Sprintf("%dx%d", im.Width, im.Height)
	byteSize := formatHumanBytes(int64(im.Bytes))
	ev.addMeta("size", size)
	ev.addMeta("bytes", byteSize)
	ev.addMeta("mime", im.MIMEType)
	if im.OriginalWidth > 0 && im.OriginalHeight > 0 && (im.OriginalWidth != im.Width || im.OriginalHeight != im.Height) {
		size = fmt.Sprintf("%dx%d -> %s", im.OriginalWidth, im.OriginalHeight, size)
	}
	ev.Entries = append(ev.Entries, LiveEntry{
		Badge:  "img",
		Tone:   "cyan",
		Path:   ev.TargetPath,
		Detail: fmt.Sprintf("(%s · %s · %s)", size, im.MIMEType, byteSize),
	})
}

func (ev *liveEventBuilder) populatePackToFrames() {
	pm, ok := ev.outcome.LiveMeta.(tools.PackLiveMeta)
	if !ok {
		return
	}
	ev.addMeta("sources", strconv.Itoa(len(pm.Sources)))
	ev.addMeta("mode", pm.Mode)
	if pm.Skipped {
		ev.addMeta("skipped", pm.SkipReason)
	} else {
		ev.addMeta("frames", strconv.Itoa(pm.FrameCount))
		if pm.Width > 0 && pm.Height > 0 {
			ev.addMeta("size", fmt.Sprintf("%dx%d", pm.Width, pm.Height))
		}
	}
	for _, src := range pm.Sources {
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "src", Tone: "cyan", Label: ev.maskText(src)})
	}
	for i, path := range pm.SavedPaths {
		ev.Entries = append(ev.Entries, LiveEntry{Badge: fmt.Sprintf("frame %d", i+1), Tone: "green", Path: path})
	}
	if ev.outcome.IsError {
		return
	}
	if first := firstLineCompact(ev.maskText(ev.outcome.Text), 140); first != "" {
		tone := "dim"
		if pm.Skipped {
			tone = "yellow"
		}
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "info", Tone: tone, Label: first})
	}
}

func (ev *liveEventBuilder) populateClock() {
	if ev.outcome.IsError {
		return
	}
	for _, ln := range splitNonEmptyLines(ev.outcome.Text) {
		if after, ok := strings.CutPrefix(ln, "Local:"); ok {
			ev.addMeta("value", strings.TrimSpace(after))
		}
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "time", Tone: "cyan", Label: truncateRunes(ln, 140)})
	}
}

func (ev *liveEventBuilder) setTargetPath(fallback string) {
	p, _ := ev.args["path"].(string)
	if strings.TrimSpace(p) == "" {
		ev.TargetPath = fallback
		return
	}
	ev.TargetPath, ev.TargetExtra = ev.resolvePath(p)
}

func extractFirstPatchHeaderPath(input string) string {
	for _, ln := range splitRawLines(input) {
		trimmed := strings.TrimSpace(ln)
		if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
			continue
		}
		inner := trimmed[1 : len(trimmed)-1]
		if idx := strings.IndexByte(inner, '#'); idx > 0 {
			inner = inner[:idx]
		}
		if arrow := strings.Index(inner, " -> "); arrow > 0 {
			inner = inner[:arrow]
		}
		inner = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(inner, "NEW "), "DEL "))
		if inner != "" {
			return inner
		}
	}
	return ""
}

func formatEditEntryDetail(d hashline.FileDiff) string {
	switch {
	case d.Removed:
		return "[deleted]"
	case d.Created:
		return fmt.Sprintf("[new +%d]", d.Added)
	case d.Added > 0 && d.Deleted > 0:
		return fmt.Sprintf("(+%d -%d)", d.Added, d.Deleted)
	case d.Added > 0:
		return fmt.Sprintf("(+%d)", d.Added)
	case d.Deleted > 0:
		return fmt.Sprintf("(-%d)", d.Deleted)
	default:
		return ""
	}
}

func stripHashlineHeaderLine(lines []string) []string {
	if len(lines) == 0 {
		return lines
	}
	first := strings.TrimSpace(lines[0])
	if strings.HasPrefix(first, "[") && strings.Contains(first, "#") && strings.HasSuffix(first, "]") {
		return lines[1:]
	}
	return lines
}

func previewBatchReadLines(lines []string, limit int) []string {
	if limit <= 0 || len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(lines), limit))
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		out = append(out, truncateRunes(ln, maxLiveSnippetRunes))
		if len(out) >= limit {
			break
		}
	}
	return out
}

func splitRawLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func splitNonEmptyLines(s string) []string {
	raw := splitRawLines(s)
	out := make([]string, 0, len(raw))
	for _, ln := range raw {
		if strings.TrimSpace(ln) != "" {
			out = append(out, ln)
		}
	}
	return out
}

func capLiveLines(lines []string) ([]string, int) {
	total := len(lines)
	if total == 0 {
		return nil, 0
	}
	out := make([]string, 0, min(total, maxLiveBodyLines))
	usedBytes := 0
	for i, ln := range lines {
		if i >= maxLiveBodyLines {
			break
		}
		if len(ln) > 1024 {
			ln = truncateRunes(ln, 512)
		}
		if usedBytes+len(ln)+1 > maxLiveBodyBytes && len(out) > 0 {
			break
		}
		out = append(out, ln)
		usedBytes += len(ln) + 1
	}
	return out, total
}

func numericArg(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

func formatHumanBytes(n int64) string {
	switch {
	case n < 0:
		return "-"
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}
