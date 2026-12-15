package mcpserver

import (
	"cmp"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/search"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
	"gosuda.org/webjjonku/internal/workspace"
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

func (ev *liveEventBuilder) populateMemoryNote() {
	key, _ := ev.args["key"].(string)
	key = strings.TrimSpace(key)
	ev.TargetExtra = key
	ev.addMeta("key", key)
	if ev.Tool == "forget_memory_note" {
		if key != "" && !ev.outcome.IsError {
			ev.Entries = append(ev.Entries, LiveEntry{Badge: "del", Tone: "red", Label: key})
		}
		return
	}
	value, _ := ev.args["value"].(string)
	if strings.TrimSpace(value) == "" {
		return
	}
	masked := ev.maskText(value)
	lines, total := capLiveLines(splitRawLines(masked))
	if total > 1 || len(masked) > 120 {
		ev.addMeta("lines", strconv.Itoa(total))
		ev.Body = &LiveBody{
			Title:      ev.Tool + ": " + key,
			TitleExtra: fmt.Sprintf(" (%d lines)", total),
			Kind:       "text",
			Lines:      lines,
			TotalLines: total,
		}
		return
	}
	badge, tone := "save", "green"
	if ev.Tool == "update_memory_note" {
		badge, tone = "update", "yellow"
	}
	ev.Entries = append(ev.Entries, LiveEntry{
		Badge: badge,
		Tone:  tone,
		Label: fmt.Sprintf("%q", firstLineCompact(masked, 120)),
	})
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

func (ev *liveEventBuilder) populateWorkspaceText() {
	ev.TargetPath = ev.Workspace
	if ev.outcome.IsError {
		return
	}
	title := strings.TrimPrefix(ev.Tool, "get_")
	if ev.Tool != "get_project_doc" {
		ev.textBody(title, "", "(%d lines)")
		return
	}
	ev.textBody(title, "", " (%d lines)")
	for _, ln := range ev.Body.Lines {
		trimmed := strings.TrimSpace(ln)
		var src string
		if file, ok := strings.CutPrefix(trimmed, "File: "); ok {
			src, _, _ = strings.Cut(strings.TrimSpace(file), " (")
			src = strings.TrimSpace(src)
		} else if source, ok := strings.CutPrefix(trimmed, "<!-- source:"); ok {
			if source, ok := strings.CutSuffix(source, "-->"); ok {
				src = strings.TrimSpace(source)
			}
		}
		if src != "" {
			ev.addMeta("source", src)
			ev.Body.Title = "project_doc: " + src
			return
		}
	}
}

func (ev *liveEventBuilder) populateSkillsRead() {
	name, _ := ev.args["name"].(string)
	ev.TargetExtra = strings.TrimSpace(name)
	resource, _ := ev.args["resource"].(string)
	resource = strings.TrimSpace(resource)
	ev.addMeta("resource", resource)
	if off, ok := numericArg(ev.args["offset"]); ok && off > 0 {
		ev.addMeta("offset", strconv.Itoa(off))
	}
	if lim, ok := numericArg(ev.args["limit"]); ok && lim > 0 {
		ev.addMeta("limit", strconv.Itoa(lim))
	}
	if ev.outcome.IsError {
		return
	}
	title := "skill"
	if ev.TargetExtra != "" {
		title = "skill: " + ev.TargetExtra
		if resource != "" {
			title += "/" + resource
		}
	}
	ev.textBody(title, "", " (%d lines)")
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

func (ev *liveEventBuilder) populateReadFile() {
	ev.setTargetPath("")
	if ev.outcome.IsError {
		return
	}
	res, ok := ev.outcome.LiveMeta.(search.ReadResult)
	bodyText := ev.outcome.Text
	if ok {
		bodyText = res.Output
		if res.CanonicalPath != "" {
			ev.TargetPath = res.CanonicalPath
		}
	}

	bodyText = ev.maskForPath(ev.TargetPath, bodyText)
	rawLines := stripHashlineHeaderLine(splitRawLines(bodyText))
	lines, total := capLiveLines(rawLines)

	ev.addMeta("lines", strconv.Itoa(total))
	badge, badgeTone := "", ""
	if res.FromCache {
		ev.addMeta("cached", "true")
		badge, badgeTone = "cached", "dim"
	}
	if res.Folded {
		ev.addMeta("folded", "true")
	}
	if res.Truncated {
		ev.addMeta("truncated", "true")
	}

	var extraParts []string
	if ev.TargetExtra != "" && ev.TargetPath != "" {
		extraParts = append(extraParts, ev.TargetExtra)
	}
	if res.Tag != "" {
		extraParts = append(extraParts, "[#"+res.Tag+"]")
	}
	extraParts = append(extraParts, fmt.Sprintf("(%d lines · %s)", total, formatHumanBytes(int64(len(bodyText)))))
	if res.Folded {
		extraParts = append(extraParts, "[folded]")
	}
	if res.Truncated {
		extraParts = append(extraParts, "[truncated]")
	}

	title := ""
	titlePath := ev.TargetPath
	if titlePath == "" {
		title = cmp.Or(ev.TargetExtra, "read_file")
	}

	titleExtra := strings.Join(extraParts, " ")
	// Keep ":45-62" attached directly to path without leading space.
	if titlePath == "" || !strings.HasPrefix(titleExtra, ":") {
		titleExtra = " " + titleExtra
	}
	ev.Body = &LiveBody{
		Title:      title,
		TitlePath:  titlePath,
		TitleExtra: titleExtra,
		Badge:      badge,
		BadgeTone:  badgeTone,
		Kind:       "code",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) populateBatchRead() {
	reqs, _ := ev.args["requests"].([]any)
	res, _ := ev.outcome.LiveMeta.(search.BatchReadResult)
	ev.Count = max(len(reqs), len(res.Items))
	if ev.Count == 0 {
		return
	}
	ev.addMeta("items", strconv.Itoa(ev.Count))
	ev.Entries = make([]LiveEntry, ev.Count)
	for i := range ev.Count {
		var req map[string]any
		if i < len(reqs) {
			req, _ = reqs[i].(map[string]any)
		}
		var item search.BatchItemResult
		if i < len(res.Items) {
			item = res.Items[i]
		}
		if item.Kind == "" {
			item.Kind, _ = req["kind"].(string)
		}
		entry := &ev.Entries[i]
		entry.Badge = fmt.Sprintf("[%d/%d] %s", i+1, ev.Count, item.Kind)
		entry.Tone = batchTone(&item)
		var details []string
		switch item.Kind {
		case "read":
			details = ev.batchFile(entry, req, &item)
		case "grep":
			details = ev.batchGrep(entry, req, item.GrepMeta)
		case "glob":
			entry.Label, entry.Path = ev.batchScopedLabel(req)
			if meta := item.GlobMeta; meta != nil {
				details = append(details, fmt.Sprintf("(%d files)", len(meta.Matches)))
				entry.Children = globEntries(meta)
			}
		default:
			entry.Label = ev.maskText(item.Label)
		}
		entry.Detail = ev.batchDetail(&item, details)
	}
}

func batchTone(item *search.BatchItemResult) string {
	switch {
	case item.Error != "":
		return "red"
	case item.Kind == "grep":
		return "magenta"
	case item.Deduplicated:
		return "dim"
	case item.Truncated:
		return "yellow"
	default:
		return "cyan"
	}
}

func (ev *liveEventBuilder) batchGrep(entry *LiveEntry, req map[string]any, meta *search.GrepResult) []string {
	entry.Label, entry.Path = ev.batchScopedLabel(req)
	var details []string
	incGlob, _ := req["include_glob"].(string)
	if glob := strings.TrimSpace(incGlob); glob != "" {
		details = append(details, fmt.Sprintf("[glob=%s]", glob))
	}
	if meta == nil {
		return details
	}
	details = append(details, fmt.Sprintf("(%d matches · %d files)", meta.MatchCount, meta.FileCount))
	for i := range meta.Files {
		f := &meta.Files[i]
		matches := f.Matches[:min(len(f.Matches), batchGrepPreviewLine)]
		entry.Children = append(entry.Children, ev.grepEntry(f, fmt.Sprintf("(%d)", f.MatchCount), matches))
	}
	return details
}

func (ev *liveEventBuilder) batchFile(entry *LiveEntry, req map[string]any, item *search.BatchItemResult) []string {
	rawPath, _ := req["path"].(string)
	absP, sel := ev.resolvePath(rawPath)
	var details []string
	if meta := item.ReadMeta; meta != nil {
		if meta.CanonicalPath != "" {
			absP = meta.CanonicalPath
		}
		if meta.Tag != "" {
			details = append(details, "[#"+meta.Tag+"]")
		}
		if meta.FromCache {
			details = append(details, "(cached)")
		}
	}
	entry.Path = absP
	if absP == "" {
		entry.Label = ev.maskText(rawPath)
	} else {
		entry.Label = sel
	}
	bodyLines := stripHashlineHeaderLine(splitRawLines(ev.maskForPath(absP, item.Output)))
	if len(bodyLines) > 0 && item.Error == "" && !item.Deduplicated {
		details = append(details, fmt.Sprintf("(%d lines)", len(bodyLines)))
		entry.Snippet = previewBatchReadLines(bodyLines, batchReadPreviewLine)
	}
	return details
}

func (ev *liveEventBuilder) batchScopedLabel(req map[string]any) (label, path string) {
	pattern, _ := req["pattern"].(string)
	label = fmt.Sprintf("%q", ev.maskText(truncateRunes(strings.TrimSpace(pattern), 60)))
	raw, _ := req["path"].(string)
	scope := strings.TrimSpace(raw)
	if scope == "" {
		return label, ""
	}
	if abs, _ := ev.resolvePath(scope); abs != "" {
		return label + " in", abs
	}
	return label + " in " + scope, ""
}

func (ev *liveEventBuilder) batchDetail(item *search.BatchItemResult, details []string) string {
	switch item.Kind {
	case "read", "grep", "glob":
		if item.Deduplicated {
			details = append(details, fmt.Sprintf("(dup of #%d)", item.DuplicateOf))
		}
		if item.Kind != "glob" && item.Truncated {
			details = append(details, "[truncated]")
		}
	}
	if item.Error != "" {
		details = append(details, "[error: "+ev.maskText(firstLineCompact(item.Error, 80))+"]")
	}
	return strings.Join(details, " ")
}

func (ev *liveEventBuilder) searchPattern() string {
	pat, _ := ev.args["pattern"].(string)
	return ev.maskText(truncateRunes(strings.TrimSpace(pat), 80))
}

func (ev *liveEventBuilder) populateGrep() {
	ev.Pattern = ev.searchPattern()
	ev.setTargetPath(ev.Workspace)

	var opts []string
	if g, ok := ev.args["include_glob"].(string); ok && strings.TrimSpace(g) != "" {
		opts = append(opts, "glob="+strings.TrimSpace(g))
	}
	if ic, ok := ev.args["ignore_case"].(bool); ok && ic {
		opts = append(opts, "-i")
	}
	if c, ok := numericArg(ev.args["context"]); ok && c > 0 {
		opts = append(opts, fmt.Sprintf("-C%d", c))
	}
	filesOnly, _ := ev.args["files_only"].(bool)
	if filesOnly {
		opts = append(opts, "files_only")
	}
	if sk, ok := numericArg(ev.args["skip"]); ok && sk > 0 {
		opts = append(opts, fmt.Sprintf("skip=%d", sk))
	}

	if res, ok := ev.outcome.LiveMeta.(search.GrepResult); ok && !ev.outcome.IsError {
		if res.UsedRipgrep {
			opts = append(opts, "rg")
		} else {
			opts = append(opts, "go")
		}
		ev.addMeta("opts", strings.Join(opts, " "))
		ev.addMeta("matches", strconv.Itoa(res.MatchCount))
		ev.addMeta("files", strconv.Itoa(res.FileCount))
		if res.Truncated {
			ev.addMeta("truncated", "true")
		}

		for i := range res.Files {
			f := &res.Files[i]
			detail := fmt.Sprintf("(%d match)", f.MatchCount)
			if f.MatchCount != 1 {
				detail = fmt.Sprintf("(%d matches)", f.MatchCount)
			}
			matches := f.Matches
			if filesOnly {
				matches = nil
			}
			ev.Entries = append(ev.Entries, ev.grepEntry(f, detail, matches))
		}
		if len(res.Files) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{
				Tone:  "dim",
				Label: "(no matches)",
			})
		}
		return
	}

	ev.addMeta("opts", strings.Join(opts, " "))
}

func (ev *liveEventBuilder) populateGlob() {
	ev.Pattern = ev.searchPattern()
	ev.setTargetPath(ev.Workspace)

	if res, ok := ev.outcome.LiveMeta.(search.GlobResult); ok && !ev.outcome.IsError {
		if res.BaseAbs != "" {
			ev.TargetPath = res.BaseAbs
		}
		ev.addMeta("files", strconv.Itoa(len(res.Matches)))
		if res.Total > len(res.Matches) {
			ev.addMeta("total", strconv.Itoa(res.Total))
		}
		if res.Partial {
			ev.addMeta("partial", "true")
		}
		ev.Entries = globEntries(&res)
		if len(res.Matches) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{
				Tone:  "dim",
				Label: "(no matches)",
			})
		}
	}
}

func (ev *liveEventBuilder) grepEntry(f *search.GrepFileSummary, detail string, matches []search.GrepMatchPreview) LiveEntry {
	entry := LiveEntry{Path: f.AbsPath, Detail: detail}
	if f.IsArtifact || f.AbsPath == "" {
		entry.Path = ""
		entry.Label = f.DisplayPath
	}
	for _, m := range matches {
		text := ev.maskForPath(f.AbsPath, truncateRunes(strings.TrimSpace(m.Text), maxLiveSnippetRunes))
		entry.Snippet = append(entry.Snippet, fmt.Sprintf("%d: %s", m.Line, text))
	}
	return entry
}

func globEntries(res *search.GlobResult) []LiveEntry {
	var entries []LiveEntry
	for _, m := range res.Matches {
		if res.RootAbs != "" && !filepath.IsAbs(m) {
			m = filepath.Join(res.RootAbs, filepath.FromSlash(m))
		}
		entries = append(entries, LiveEntry{Path: m})
	}
	return entries
}

func (ev *liveEventBuilder) populateListDir() {
	ev.setTargetPath(ev.Workspace)
	if hidden, ok := ev.args["include_hidden"].(bool); ok && hidden {
		ev.addMeta("hidden", "true")
	}

	if res, ok := ev.outcome.LiveMeta.(search.ListDirResult); ok && !ev.outcome.IsError {
		if res.AbsPath != "" {
			ev.TargetPath = res.AbsPath
		}
		ev.addMeta("dirs", strconv.Itoa(res.Dirs))
		ev.addMeta("files", strconv.Itoa(res.Files))
		if res.Truncated {
			ev.addMeta("total", strconv.Itoa(res.Total))
		}
		for _, ent := range res.Entries {
			if ent.IsDir {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "dir",
					Tone:  "cyan",
					Label: ev.maskText(ent.Name) + "/",
				})
				continue
			}
			detail := ""
			if ent.Size >= 0 {
				detail = "(" + formatHumanBytes(ent.Size) + ")"
			}
			ev.Entries = append(ev.Entries, LiveEntry{
				Label:  ev.maskText(ent.Name),
				Detail: detail,
			})
		}
		if len(res.Entries) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{
				Tone:  "dim",
				Label: "(empty directory)",
			})
		}
	}
}

func (ev *liveEventBuilder) populateTree() {
	ev.setTargetPath(ev.Workspace)

	if res, ok := ev.outcome.LiveMeta.(search.TreeResult); ok && !ev.outcome.IsError {
		if res.AbsPath != "" {
			ev.TargetPath = res.AbsPath
		}
		ev.addMeta("depth", strconv.Itoa(res.Depth))
		ev.addMeta("entries", strconv.Itoa(res.Nodes))
		if res.Truncated {
			ev.addMeta("truncated", "true")
		}
		lines, total := capLiveLines(splitRawLines(ev.maskText(res.Output)))
		ev.Body = &LiveBody{
			Title:      "tree",
			TitlePath:  ev.TargetPath,
			TitleExtra: fmt.Sprintf(" (depth=%d · %d entries)", res.Depth, res.Nodes),
			Kind:       "tree",
			Lines:      lines,
			TotalLines: total,
		}
	}
}

func (ev *liveEventBuilder) populateExec() {
	rawCmd, _ := ev.args["cmd"].(string)
	maskedCmd := ev.maskText(strings.TrimSpace(rawCmd))
	if maskedCmd != "" {
		ev.Command = firstLineCompact(maskedCmd, 120)
	}
	if sh, ok := ev.args["shell"].(string); ok && strings.TrimSpace(sh) != "" {
		ev.addMeta("shell", strings.TrimSpace(sh))
	}
	if rawMode, ok := ev.args["raw"].(bool); ok && rawMode {
		ev.addMeta("raw", "true")
	}
	ev.TargetPath = ev.Workspace

	execRes, hasExec := ev.execResult()

	if !hasExec || ev.outcome.IsError {
		return
	}

	badge, badgeTone := ev.execBadge(execRes)
	rawOut := ev.maskText(execRes.Output)
	outLines := splitRawLines(rawOut)
	if len(outLines) == 0 {
		outLines = []string{"(no output)"}
	}

	// If the command was truncated on the summary line or spans multiple lines,
	// prepend the complete command inside the exec card before stdout/stderr.
	var bodyInput []string
	if strings.Contains(maskedCmd, "\n") || len(maskedCmd) > 120 {
		for _, cl := range splitRawLines(maskedCmd) {
			bodyInput = append(bodyInput, "$ "+cl)
		}
		bodyInput = append(bodyInput, "---")
	}
	bodyInput = append(bodyInput, outLines...)

	lines, total := capLiveLines(bodyInput)
	ev.Body = &LiveBody{
		Title:      "$ " + ev.Command,
		Badge:      badge,
		BadgeTone:  badgeTone,
		Kind:       "exec",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) populateWriteStdin() {
	sidStr := ""
	if sid, ok := numericArg(ev.args["session_id"]); ok && sid > 0 {
		sidStr = strconv.Itoa(sid)
		ev.TargetExtra = "s_" + sidStr
		ev.addMeta("session", "s_"+sidStr)
	}
	chars, _ := ev.args["chars"].(string)
	if chars != "" {
		ev.addMeta("input", strconv.Quote(truncateRunes(ev.maskText(chars), 40)))
	}
	if fk, ok := ev.args["force_kill"].(bool); ok && fk {
		ev.addMeta("force_kill", "true")
	}

	execRes, hasExec := ev.execResult()
	if !hasExec || ev.outcome.IsError {
		return
	}

	badge, badgeTone := ev.execBadge(execRes)
	title := "stdin -> s_" + sidStr
	if chars != "" {
		title += fmt.Sprintf(" (%s)", strconv.Quote(truncateRunes(ev.maskText(chars), 40)))
	} else {
		title += " (poll)"
	}
	lines, total := capLiveLines(splitRawLines(ev.maskText(execRes.Output)))
	if total == 0 {
		lines = []string{"(no new output)"}
		total = 1
	}
	ev.Body = &LiveBody{
		Title:      title,
		Badge:      badge,
		BadgeTone:  badgeTone,
		Kind:       "exec",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) execResult() (execmgr.ExecResult, bool) {
	if em, ok := ev.outcome.LiveMeta.(tools.ExecLiveMeta); ok {
		if ev.Tool == "exec_command" && em.Workdir != "" {
			ev.TargetPath = em.Workdir
		}
		return em.Result, true
	}
	res, ok := ev.outcome.Structured.(execmgr.ExecResult)
	return res, ok
}

func (ev *liveEventBuilder) execBadge(res execmgr.ExecResult) (badge, tone string) {
	if res.Exited {
		code := 0
		if res.ExitCode != nil {
			code = *res.ExitCode
		}
		ev.addMeta("exit", strconv.Itoa(code))
		if code == 0 {
			return fmt.Sprintf("exit 0 · %dms", ev.DurationMs), "green"
		}
		return fmt.Sprintf("exit %d · %dms", code, ev.DurationMs), "red"
	}
	ev.addMeta("state", "running")
	if res.SessionID > 0 {
		ev.addMeta("sid", fmt.Sprintf("s_%d", res.SessionID))
		return fmt.Sprintf("running · s_%d", res.SessionID), "yellow"
	}
	return "running", "yellow"
}

func (ev *liveEventBuilder) setGitTarget() {
	ev.TargetPath = ev.Workspace
	if gm, ok := ev.outcome.LiveMeta.(tools.GitLiveMeta); ok && gm.RepoRoot != "" {
		ev.TargetPath = gm.RepoRoot
	} else if p, ok := ev.args["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, _ = ev.resolvePath(p)
	}
}

func (ev *liveEventBuilder) populateGitStatus() {
	ev.setGitTarget()
	if ev.outcome.IsError {
		return
	}

	branch := ""
	dirty := 0
	for _, raw := range splitRawLines(ev.maskText(ev.outcome.Text)) {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if after, ok := strings.CutPrefix(line, "## "); ok {
			b := after
			if idx := strings.Index(b, "..."); idx >= 0 {
				b = b[:idx]
			}
			branch = strings.TrimSpace(b)
			continue
		}
		if len(line) >= 3 && line[2] == ' ' {
			code := strings.TrimSpace(line[:2])
			relFile := strings.TrimSpace(line[3:])
			dirty++
			tone := "yellow"
			switch {
			case code == "??" || strings.Contains(code, "A"):
				tone = "green"
			case strings.Contains(code, "D"):
				tone = "red"
			}
			entry := LiveEntry{
				Badge: code,
				Tone:  tone,
			}
			if ev.TargetPath != "" && !strings.Contains(relFile, " -> ") {
				entry.Path = filepath.Join(ev.TargetPath, filepath.FromSlash(relFile))
			} else {
				entry.Label = relFile
			}
			ev.Entries = append(ev.Entries, entry)
		}
	}
	if branch != "" {
		ev.addMeta("branch", branch)
	}
	if dirty > 0 {
		ev.addMeta("dirty", strconv.Itoa(dirty))
	} else {
		ev.addMeta("clean", "true")
		label := "working tree clean"
		if branch != "" {
			label += " (" + branch + ")"
		}
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: "clean",
			Tone:  "green",
			Label: label,
		})
	}
}

func (ev *liveEventBuilder) populateGitLog() {
	ev.setGitTarget()
	if ev.outcome.IsError {
		return
	}

	oneline := true
	if ol, ok := ev.args["oneline"].(bool); ok {
		oneline = ol
	}
	if oneline {
		raw := ev.maskText(ev.outcome.Text)
		lines := splitNonEmptyLines(raw)
		ev.addMeta("count", strconv.Itoa(len(lines)))
		for _, ln := range lines {
			fields := strings.SplitN(ln, " ", 2)
			if len(fields) == 2 && len(fields[0]) >= 6 && len(fields[0]) <= 12 {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: fields[0],
					Tone:  "yellow",
					Label: truncateRunes(fields[1], 120),
				})
			} else {
				ev.Entries = append(ev.Entries, LiveEntry{Label: truncateRunes(ln, 120)})
			}
		}
		if len(lines) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{Tone: "dim", Label: "(no commits)"})
		}
		return
	}
	ev.textBody("git_log", ev.TargetPath, " (%d lines)")
}

func (ev *liveEventBuilder) populateShowDiff() {
	ev.TargetPath = ev.Workspace
	since := "last_diff"
	if gm, ok := ev.outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		if gm.Since != "" {
			since = gm.Since
		}
	}
	if p, ok := ev.args["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, _ = ev.resolvePath(p)
	}
	ev.addMeta("since", since)
	if ev.outcome.IsError {
		return
	}
	rawLines := splitRawLines(ev.maskText(ev.outcome.Text))
	diffFiles := 0
	for _, ln := range rawLines {
		if strings.HasPrefix(ln, "diff --git ") {
			diffFiles++
		}
	}
	if diffFiles > 0 {
		ev.addMeta("files", strconv.Itoa(diffFiles))
	}
	lines, total := capLiveLines(rawLines)
	if total == 0 {
		lines = []string{"(no changes)"}
		total = 1
	}
	ev.addMeta("lines", strconv.Itoa(total))
	ev.Body = &LiveBody{
		Title:      "diff",
		TitlePath:  ev.TargetPath,
		TitleExtra: fmt.Sprintf(" (since=%s · %d lines)", since, total),
		Kind:       "diff",
		Lines:      lines,
		TotalLines: total,
	}
}

func (ev *liveEventBuilder) populateGitCommit() {
	ev.TargetPath = ev.Workspace
	var committedPaths []string
	if gm, ok := ev.outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		committedPaths = gm.Paths
	} else if wd, ok := ev.args["workdir"].(string); ok && strings.TrimSpace(wd) != "" {
		ev.TargetPath, _ = ev.resolvePath(wd)
	}
	if sa, ok := ev.args["stage_all"].(bool); ok && sa {
		ev.addMeta("stage_all", "true")
	}
	if msg, ok := ev.args["message"].(string); ok && strings.TrimSpace(msg) != "" {
		ev.TargetExtra = ev.maskText(firstLineCompact(msg, 72))
	}
	if ev.outcome.IsError {
		return
	}
	if m := gitCommitHashRE.FindStringSubmatch(ev.outcome.Text); len(m) == 2 {
		ev.addMeta("commit", m[1])
	}
	if len(committedPaths) > 0 {
		ev.addMeta("files", strconv.Itoa(len(committedPaths)))
		for _, p := range committedPaths {
			full := p
			if ev.TargetPath != "" && !filepath.IsAbs(p) {
				full = filepath.Join(ev.TargetPath, filepath.FromSlash(p))
			}
			ev.Entries = append(ev.Entries, LiveEntry{Badge: "file", Tone: "green", Path: full})
		}
	}
	for _, ln := range splitNonEmptyLines(ev.maskText(ev.outcome.Text)) {
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: "git",
			Tone:  "cyan",
			Label: truncateRunes(ln, 140),
		})
	}
}

func (ev *liveEventBuilder) populateGitPush() {
	ev.TargetPath = ev.Workspace
	remote := "origin"
	branch := ""
	if gm, ok := ev.outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		if gm.Remote != "" {
			remote = gm.Remote
		}
		branch = gm.Branch
	} else {
		if wd, ok := ev.args["workdir"].(string); ok && strings.TrimSpace(wd) != "" {
			ev.TargetPath, _ = ev.resolvePath(wd)
		}
		if rm, ok := ev.args["remote"].(string); ok && strings.TrimSpace(rm) != "" {
			remote = strings.TrimSpace(rm)
		}
		if br, ok := ev.args["branch"].(string); ok && strings.TrimSpace(br) != "" {
			branch = strings.TrimSpace(br)
		}
	}
	ev.addMeta("remote", remote)
	if branch != "" {
		ev.addMeta("branch", branch)
	}
	if !ev.outcome.IsError {
		outLines := splitNonEmptyLines(ev.maskText(ev.outcome.Text))
		for _, ln := range outLines {
			ev.Entries = append(ev.Entries, LiveEntry{Badge: "git", Tone: "green", Label: truncateRunes(ln, 140)})
		}
		if len(outLines) == 0 {
			target := remote
			if branch != "" {
				target += "/" + branch
			}
			ev.Entries = append(ev.Entries, LiveEntry{Badge: "pushed", Tone: "green", Label: target})
		}
	}
}

func (ev *liveEventBuilder) populateLSP() {
	if act, ok := ev.args["action"].(string); ok {
		ev.Action = strings.TrimSpace(act)
	}
	ev.setTargetPath("")
	if lm, ok := ev.outcome.LiveMeta.(tools.LSPLiveMeta); ok && lm.AbsPath != "" {
		ev.TargetPath = lm.AbsPath
	}
	if lineNum, ok := numericArg(ev.args["line"]); ok && lineNum > 0 {
		ev.TargetExtra = fmt.Sprintf(":%d", lineNum)
	}
	if sym, ok := ev.args["symbol"].(string); ok && strings.TrimSpace(sym) != "" {
		ev.addMeta("symbol", ev.maskText(strings.TrimSpace(sym)))
	}
	if nn, ok := ev.args["new_name"].(string); ok && strings.TrimSpace(nn) != "" {
		ev.addMeta("new_name", ev.maskText(strings.TrimSpace(nn)))
	}
	if q, ok := ev.args["query"].(string); ok && strings.TrimSpace(q) != "" {
		ev.addMeta("query", ev.maskText(strings.TrimSpace(q)))
	}
	if applyFlag, ok := ev.args["apply"].(bool); ok && applyFlag {
		ev.addMeta("apply", "true")
	}
	if ev.outcome.IsError {
		return
	}

	raw := ev.maskText(ev.outcome.Text)
	if ev.Action == "hover" {
		lines, total := capLiveLines(splitRawLines(raw))
		ev.Body = &LiveBody{
			Title:      "lsp hover",
			TitlePath:  ev.TargetPath,
			TitleExtra: ev.TargetExtra,
			Kind:       "text",
			Lines:      lines,
			TotalLines: total,
		}
		return
	}

	if len(ev.outcome.Diffs) > 0 {
		// Rename/code_actions with apply=true already emit rich diff cards.
		ev.addMeta("applied", strconv.Itoa(len(ev.outcome.Diffs)))
		return
	}

	lines := splitNonEmptyLines(raw)
	ev.addMeta("results", strconv.Itoa(len(lines)))
	for _, ln := range lines {
		tone := ""
		if ev.Action == "diagnostics" {
			lower := strings.ToLower(ln)
			if strings.Contains(lower, "[error]") || strings.Contains(lower, "error:") {
				tone = "red"
			} else if strings.Contains(lower, "[warning]") || strings.Contains(lower, "warning:") {
				tone = "yellow"
			}
		}
		ev.Entries = append(ev.Entries, LiveEntry{
			Tone:  tone,
			Label: truncateRunes(ln, 160),
		})
	}
	if len(lines) == 0 {
		ev.Entries = append(ev.Entries, LiveEntry{Tone: "dim", Label: "(no results)"})
	}
}

func (ev *liveEventBuilder) populateWorkspaceLines() {
	ev.TargetPath = ev.Workspace
	if ev.outcome.IsError {
		return
	}
	lines := splitNonEmptyLines(ev.maskText(ev.outcome.Text))
	if ev.Tool == "recall" {
		ev.addMeta("lines", strconv.Itoa(len(lines)))
	}
	for _, ln := range lines {
		ev.Entries = append(ev.Entries, LiveEntry{Label: truncateRunes(ln, 140)})
	}
}

func (ev *liveEventBuilder) populateUpdatePlan() {
	if expl, ok := ev.args["explanation"].(string); ok && strings.TrimSpace(expl) != "" {
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: "note",
			Tone:  "cyan",
			Label: ev.maskText(firstLineCompact(expl, 140)),
		})
	}
	rawPlan, ok := ev.args["plan"].([]any)
	if !ok {
		return
	}
	done, inProg, pend := 0, 0, 0
	for _, raw := range rawPlan {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		step, _ := m["step"].(string)
		st, _ := m["status"].(string)
		badge := "[ ]"
		tone := "dim"
		switch st {
		case "completed":
			done++
			badge = "[x]"
			tone = "green"
		case "in_progress":
			inProg++
			badge = "[>]"
			tone = "yellow"
		default:
			pend++
		}
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: badge,
			Tone:  tone,
			Label: ev.maskText(firstLineCompact(step, 140)),
		})
	}
	ev.addMeta("done", strconv.Itoa(done))
	if inProg > 0 {
		ev.addMeta("in_progress", strconv.Itoa(inProg))
	}
	if pend > 0 {
		ev.addMeta("pending", strconv.Itoa(pend))
	}
}

func (ev *liveEventBuilder) populateProjectSelection() {
	info, ok := ev.outcome.LiveMeta.(workspace.RootInfo)
	if ev.outcome.IsError || !ok {
		ev.setTargetPath("")
		return
	}

	ev.Workspace = info.Path
	ev.TargetPath = info.Path
	entry := LiveEntry{Badge: "root", Tone: "green", Path: info.Path}
	if info.Worktree {
		ev.addMeta("worktree", "true")
		entry.Detail = "(worktree)"
	}
	ev.Entries = append(ev.Entries, entry)
}

func (ev *liveEventBuilder) populateListProjects() {
	meta, ok := ev.outcome.LiveMeta.(tools.ProjectListLiveMeta)
	if !ok || ev.outcome.IsError {
		return
	}
	ev.Pattern = truncateRunes(ev.maskText(meta.Query), 80)
	ev.Count = len(meta.Rows)
	if meta.Truncated {
		ev.addMeta("truncated", "true")
	}
	if ev.Count == 0 {
		ev.Entries = []LiveEntry{{Tone: "dim", Label: meta.EmptyLabel}}
		return
	}
	ev.Entries = make([]LiveEntry, ev.Count)
	for i, row := range meta.Rows {
		badge, tone := "repo", "cyan"
		if row.Active {
			badge, tone = "active", "green"
		}
		ev.Entries[i] = LiveEntry{
			Badge: badge,
			Tone:  tone,
			Label: truncateRunes(strings.TrimSpace(ev.maskText(row.Label)), 160),
		}
	}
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

func (ev *liveEventBuilder) populateSkillsList() {
	if ev.outcome.IsError {
		return
	}
	lines := splitNonEmptyLines(ev.maskText(ev.outcome.Text))
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			trimmed = strings.TrimSpace(trimmed[2:])
		}
		ev.Entries = append(ev.Entries, LiveEntry{Label: truncateRunes(trimmed, 140)})
	}
	ev.Count = len(ev.Entries)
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
