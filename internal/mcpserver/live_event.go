package mcpserver

import (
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

func buildToolLiveEvent(
	r *Runtime,
	ts time.Time,
	callID, chatID, toolName, status string,
	durationMs int64,
	activeRoot string,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	diagLines []string,
	errField string,
	shieldSecrets bool,
) ToolLiveEvent {
	mask := func(s string) string {
		if !shieldSecrets || s == "" {
			return s
		}
		if r != nil && r.vault != nil {
			m, _ := r.vault.MaskString(s)
			return m
		}
		m, _ := secretshield.MaskString(s)
		return m
	}
	maskForPath := func(filePath, s string) string {
		if !shieldSecrets || s == "" {
			return s
		}
		if r != nil && r.vault != nil {
			m, _ := r.vault.MaskStringForPath(filePath, s)
			return m
		}
		m, _ := secretshield.MaskStringForPath(filePath, s)
		return m
	}

	ev := ToolLiveEvent{
		Time:       ts,
		CallID:     callID,
		ChatID:     chatID,
		Tool:       toolName,
		Status:     status,
		DurationMs: durationMs,
		Workspace:  activeRoot,
		Error:      mask(firstLineCompact(errField, 140)),
	}

	if wsArg, ok := parsedArgs["workspace"].(string); ok && strings.TrimSpace(wsArg) != "" && r.workspace != nil {
		if resolved, err := r.workspace.ResolvePath(strings.TrimSpace(wsArg)); err == nil && resolved.Root != "" {
			ev.Workspace = resolved.Root
		}
	}

	resolveArgPath := func(raw string) (absPath, extra string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return "", ""
		}
		if strings.HasPrefix(raw, "artifact://") {
			return "", raw
		}
		base, sel := splitReadSelector(raw)
		if r.workspace != nil {
			if resolved, err := r.workspace.ResolvePath(base); err == nil && resolved.AbsPath != "" {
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

	addMeta := func(k, v string) {
		if k == "" || v == "" {
			return
		}
		ev.Meta = append(ev.Meta, LiveKV{Key: k, Value: mask(v)})
	}

	switch toolName {
	case "read_file":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
		if !outcome.IsError {
			populateReadFileLive(&ev, outcome, maskForPath, addMeta)
		}

	case "batch_read":
		populateBatchReadLive(&ev, parsedArgs, outcome, resolveArgPath, mask, maskForPath, addMeta)

	case "write_file":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
		if !outcome.IsError {
			if len(outcome.Diffs) > 0 {
				d := outcome.Diffs[0]
				if d.AbsPath != "" {
					ev.TargetPath = d.AbsPath
				}
				if d.Created {
					addMeta("mode", "new")
				} else {
					addMeta("mode", "overwrite")
				}
			}
			if len(outcome.ModifiedFiles) > 0 {
				content := outcome.ModifiedFiles[0].Content
				addMeta("lines", strconv.Itoa(len(splitRawLines(content))))
				addMeta("bytes", formatHumanBytes(int64(len(content))))
			}
		}

	case "edit":
		if len(outcome.Diffs) > 0 {
			ev.TargetPath = outcome.Diffs[0].AbsPath
			if outcome.Diffs[0].MoveAbsPath != "" {
				ev.TargetPath = outcome.Diffs[0].MoveAbsPath
			}
			if len(outcome.Diffs) > 1 {
				ev.Count = len(outcome.Diffs)
				ev.TargetExtra = fmt.Sprintf("+%d files", len(outcome.Diffs)-1)
				for _, d := range outcome.Diffs {
					p := d.AbsPath
					if d.MoveAbsPath != "" {
						p = d.MoveAbsPath
					}
					detail := formatEditEntryDetail(d)
					ev.Entries = append(ev.Entries, LiveEntry{
						Path:   p,
						Detail: detail,
					})
				}
			}
		} else {
			if rawInput, ok := parsedArgs["input"].(string); ok {
				if firstHeaderPath := extractFirstPatchHeaderPath(rawInput); firstHeaderPath != "" {
					ev.TargetPath, _ = resolveArgPath(firstHeaderPath)
				}
			}
			if !outcome.IsError && strings.TrimSpace(outcome.Text) != "" {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "noop",
					Tone:  "dim",
					Label: mask(firstLineCompact(outcome.Text, 140)),
				})
			}
		}
		if !outcome.IsError {
			for _, ln := range splitNonEmptyLines(outcome.Text) {
				trimmed := strings.TrimSpace(ln)
				if strings.HasPrefix(trimmed, "- dropped ") {
					ev.Entries = append(ev.Entries, LiveEntry{
						Badge: "drop",
						Tone:  "yellow",
						Label: mask(truncateRunes(strings.TrimPrefix(trimmed, "- "), 140)),
					})
				}
			}
		}
		if len(outcome.Warnings) > 0 {
			addMeta("warn", strconv.Itoa(len(outcome.Warnings)))
			for _, w := range outcome.Warnings {
				if strings.Contains(w, "BOUNDARY WARNING") {
					ev.Entries = append(ev.Entries, LiveEntry{
						Badge: "warn",
						Tone:  "yellow",
						Label: mask(truncateRunes(w, 140)),
					})
				}
			}
		}

	case "grep":
		populateGrepLive(&ev, parsedArgs, outcome, resolveArgPath, mask, maskForPath, addMeta)

	case "glob":
		populateGlobLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "list_directory":
		populateListDirLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "tree":
		populateTreeLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "exec_command":
		populateExecLive(&ev, parsedArgs, outcome, durationMs, mask, addMeta)

	case "write_stdin":
		populateWriteStdinLive(&ev, parsedArgs, outcome, durationMs, mask, addMeta)

	case "git_status":
		populateGitStatusLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "git_log":
		populateGitLogLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "show_diff":
		populateShowDiffLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "git_commit":
		populateGitCommitLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "git_push":
		populateGitPushLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "lsp":
		populateLSPLive(&ev, parsedArgs, outcome, resolveArgPath, mask, addMeta)

	case "remember", "update_memory_note":
		key := ""
		if k, ok := parsedArgs["key"].(string); ok && strings.TrimSpace(k) != "" {
			key = strings.TrimSpace(k)
			ev.TargetExtra = key
			addMeta("key", key)
		}
		if v, ok := parsedArgs["value"].(string); ok && strings.TrimSpace(v) != "" {
			maskedVal := mask(v)
			valLines, total := capLiveLines(splitRawLines(maskedVal))
			if total > 1 || len(maskedVal) > 120 {
				addMeta("lines", strconv.Itoa(total))
				ev.Body = &LiveBody{
					Title:      toolName + ": " + key,
					TitleExtra: fmt.Sprintf(" (%d lines)", total),
					Kind:       "text",
					Lines:      valLines,
					TotalLines: total,
				}
			} else {
				badge := "save"
				tone := "green"
				if toolName == "update_memory_note" {
					badge = "update"
					tone = "yellow"
				}
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: badge,
					Tone:  tone,
					Label: fmt.Sprintf("%q", firstLineCompact(maskedVal, 120)),
				})
			}
		}

	case "forget_memory_note":
		if k, ok := parsedArgs["key"].(string); ok && strings.TrimSpace(k) != "" {
			key := strings.TrimSpace(k)
			ev.TargetExtra = key
			addMeta("key", key)
			if !outcome.IsError {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "del",
					Tone:  "red",
					Label: key,
				})
			}
		}

	case "recall":
		ev.TargetPath = ev.Workspace
		if !outcome.IsError {
			populateRecallLive(&ev, outcome.Text, mask, addMeta)
		}

	case "update_plan":
		populateUpdatePlanLive(&ev, parsedArgs, mask, addMeta)

	case "session_handoff":
		ev.TargetPath = ev.Workspace
		if !outcome.IsError {
			lines, total := capLiveLines(splitRawLines(mask(outcome.Text)))
			addMeta("lines", strconv.Itoa(total))
			ev.Body = &LiveBody{
				Title:      "session_handoff",
				TitleExtra: fmt.Sprintf("(%d lines)", total),
				Kind:       "text",
				Lines:      lines,
				TotalLines: total,
			}
		}

	case "list_projects":
		if !outcome.IsError {
			populateListProjectsLive(&ev, r, parsedArgs, outcome.Text, mask, addMeta)
		}

	case "set_project_root":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
		wt, _ := parsedArgs["create_worktree"].(bool)
		if wt {
			addMeta("worktree", "true")
		}
		if !outcome.IsError {
			detail := ""
			if wt {
				detail = "(worktree)"
			}
			ev.Entries = append(ev.Entries, LiveEntry{
				Badge:  "root",
				Tone:   "green",
				Path:   ev.TargetPath,
				Detail: detail,
			})
		}

	case "get_environment":
		ev.TargetPath = ev.Workspace
		if !outcome.IsError {
			for _, ln := range splitNonEmptyLines(mask(outcome.Text)) {
				ev.Entries = append(ev.Entries, LiveEntry{Label: truncateRunes(ln, 140)})
			}
		}

	case "get_agent_brief":
		ev.TargetPath = ev.Workspace
		if !outcome.IsError {
			lines, total := capLiveLines(splitRawLines(mask(outcome.Text)))
			addMeta("lines", strconv.Itoa(total))
			ev.Body = &LiveBody{
				Title:      "agent_brief",
				TitleExtra: fmt.Sprintf("(%d lines)", total),
				Kind:       "text",
				Lines:      lines,
				TotalLines: total,
			}
		}

	case "get_project_doc":
		ev.TargetPath = ev.Workspace
		if !outcome.IsError {
			lines, total := capLiveLines(splitRawLines(mask(outcome.Text)))
			addMeta("lines", strconv.Itoa(total))
			docTitle := "project_doc"
			for _, ln := range lines {
				trimmed := strings.TrimSpace(ln)
				var src string
				switch {
				case strings.HasPrefix(trimmed, "File: "):
					src = strings.TrimSpace(strings.TrimPrefix(trimmed, "File: "))
					if idx := strings.Index(src, " ("); idx > 0 {
						src = strings.TrimSpace(src[:idx])
					}
				case strings.HasPrefix(trimmed, "<!-- source:") && strings.HasSuffix(trimmed, "-->"):
					src = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, "<!-- source:"), "-->"))
				}
				if src != "" {
					addMeta("source", src)
					docTitle = "project_doc: " + src
					break
				}
			}
			ev.Body = &LiveBody{
				Title:      docTitle,
				TitleExtra: fmt.Sprintf(" (%d lines)", total),
				Kind:       "text",
				Lines:      lines,
				TotalLines: total,
			}
		}

	case "skills_list":
		if !outcome.IsError {
			populateSkillsListLive(&ev, outcome.Text, mask)
		}

	case "skills_read":
		if name, ok := parsedArgs["name"].(string); ok {
			ev.TargetExtra = strings.TrimSpace(name)
		}
		resName := ""
		if res, ok := parsedArgs["resource"].(string); ok && strings.TrimSpace(res) != "" {
			resName = strings.TrimSpace(res)
			addMeta("resource", resName)
		}
		if off, ok := numericArg(parsedArgs["offset"]); ok && off > 0 {
			addMeta("offset", strconv.Itoa(off))
		}
		if lim, ok := numericArg(parsedArgs["limit"]); ok && lim > 0 {
			addMeta("limit", strconv.Itoa(lim))
		}
		if !outcome.IsError {
			lines, total := capLiveLines(splitRawLines(mask(outcome.Text)))
			addMeta("lines", strconv.Itoa(total))
			title := "skill"
			if ev.TargetExtra != "" {
				title = "skill: " + ev.TargetExtra
				if resName != "" {
					title += "/" + resName
				}
			}
			ev.Body = &LiveBody{
				Title:      title,
				TitleExtra: fmt.Sprintf(" (%d lines)", total),
				Kind:       "text",
				Lines:      lines,
				TotalLines: total,
			}
		}

	case "view_image":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
		if im, ok := outcome.LiveMeta.(tools.ImageLiveMeta); ok {
			if im.AbsPath != "" {
				ev.TargetPath = im.AbsPath
			}
			addMeta("size", fmt.Sprintf("%dx%d", im.Width, im.Height))
			addMeta("bytes", formatHumanBytes(int64(im.Bytes)))
			if im.MIMEType != "" {
				addMeta("mime", im.MIMEType)
			}
			dimDetail := fmt.Sprintf("%dx%d", im.Width, im.Height)
			if im.OriginalWidth > 0 && im.OriginalHeight > 0 && (im.OriginalWidth != im.Width || im.OriginalHeight != im.Height) {
				dimDetail = fmt.Sprintf("%dx%d -> %dx%d", im.OriginalWidth, im.OriginalHeight, im.Width, im.Height)
			}
			ev.Entries = append(ev.Entries, LiveEntry{
				Badge:  "img",
				Tone:   "cyan",
				Path:   ev.TargetPath,
				Detail: fmt.Sprintf("(%s · %s · %s)", dimDetail, im.MIMEType, formatHumanBytes(int64(im.Bytes))),
			})
		}

	case "pack_to_frames":
		if pm, ok := outcome.LiveMeta.(tools.PackLiveMeta); ok {
			addMeta("sources", strconv.Itoa(len(pm.Sources)))
			if pm.Mode != "" {
				addMeta("mode", pm.Mode)
			}
			if pm.Skipped {
				addMeta("skipped", pm.SkipReason)
			} else {
				addMeta("frames", strconv.Itoa(pm.FrameCount))
				if pm.Width > 0 && pm.Height > 0 {
					addMeta("size", fmt.Sprintf("%dx%d", pm.Width, pm.Height))
				}
			}
			for _, src := range pm.Sources {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "src",
					Tone:  "cyan",
					Label: mask(src),
				})
			}
			for i, sp := range pm.SavedPaths {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: fmt.Sprintf("frame %d", i+1),
					Tone:  "green",
					Path:  sp,
				})
			}
			if !outcome.IsError {
				if first := firstLineCompact(mask(outcome.Text), 140); first != "" {
					tone := "dim"
					if pm.Skipped {
						tone = "yellow"
					}
					ev.Entries = append(ev.Entries, LiveEntry{
						Badge: "info",
						Tone:  tone,
						Label: first,
					})
				}
			}
		}

	case "clock_curr_time":
		if !outcome.IsError {
			for _, ln := range splitNonEmptyLines(outcome.Text) {
				if strings.HasPrefix(ln, "Local:") {
					addMeta("value", strings.TrimSpace(strings.TrimPrefix(ln, "Local:")))
				}
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "time",
					Tone:  "cyan",
					Label: truncateRunes(ln, 140),
				})
			}
		}

	default:
		if !outcome.IsError && strings.TrimSpace(outcome.Text) != "" {
			lines, total := capLiveLines(splitRawLines(mask(outcome.Text)))
			addMeta("lines", strconv.Itoa(total))
			ev.Body = &LiveBody{
				Title:      toolName,
				TitlePath:  ev.TargetPath,
				TitleExtra: fmt.Sprintf(" (%d lines)", total),
				Kind:       "text",
				Lines:      lines,
				TotalLines: total,
			}
		}
	}

	// Universal detailed error card whenever any tool fails with multi-line or long output.
	if outcome.IsError && ev.Body == nil && strings.TrimSpace(outcome.Text) != "" {
		maskedErr := maskForPath(ev.TargetPath, outcome.Text)
		errLines, total := capLiveLines(splitRawLines(maskedErr))
		if total > 1 || len(maskedErr) > 120 {
			errTitleExtra := ev.TargetExtra
			if errTitleExtra != "" && !strings.HasPrefix(errTitleExtra, ":") && !strings.HasPrefix(errTitleExtra, " ") {
				errTitleExtra = " (" + errTitleExtra + ")"
			}
			ev.Body = &LiveBody{
				Title:      toolName + " error",
				TitlePath:  ev.TargetPath,
				TitleExtra: errTitleExtra,
				Badge:      "error",
				BadgeTone:  "red",
				Kind:       "error",
				Lines:      errLines,
				TotalLines: total,
			}
		}
	}

	if len(diagLines) > 0 {
		ev.Diagnostics = make([]string, len(diagLines))
		for i, line := range diagLines {
			ev.Diagnostics[i] = mask(line)
		}
	}

	if len(outcome.Diffs) > 0 {
		ev.Diffs = make([]hashline.FileDiff, len(outcome.Diffs))
		for i, d := range outcome.Diffs {
			cp := d
			diffPath := d.AbsPath
			if diffPath == "" {
				diffPath = d.RelPath
			}
			if len(d.Hunks) > 0 {
				cp.Hunks = make([]hashline.DiffHunk, len(d.Hunks))
				for hi, h := range d.Hunks {
					hc := h
					hc.Context = maskForPath(diffPath, h.Context)
					if len(h.Lines) > 0 {
						hc.Lines = make([]hashline.DiffLine, len(h.Lines))
						for li, ln := range h.Lines {
							lc := ln
							lc.Text = maskForPath(diffPath, ln.Text)
							hc.Lines[li] = lc
						}
					}
					cp.Hunks[hi] = hc
				}
			}
			ev.Diffs[i] = cp
		}
	}

	return ev
}

func populateReadFileLive(ev *ToolLiveEvent, outcome tools.ToolOutcome, maskForPath func(string, string) string, addMeta func(string, string)) {
	var bodyText string
	var tag string
	var fromCache, folded, truncated bool
	if res, ok := outcome.LiveMeta.(search.ReadResult); ok {
		if res.CanonicalPath != "" {
			ev.TargetPath = res.CanonicalPath
		}
		tag = res.Tag
		fromCache = res.FromCache
		folded = res.Folded
		truncated = res.Truncated
		bodyText = res.Output
	} else {
		bodyText = outcome.Text
	}

	bodyText = maskForPath(ev.TargetPath, bodyText)
	rawLines := stripHashlineHeaderLine(splitRawLines(bodyText))
	lines, total := capLiveLines(rawLines)

	addMeta("lines", strconv.Itoa(total))
	if fromCache {
		addMeta("cached", "true")
	}
	if folded {
		addMeta("folded", "true")
	}
	if truncated {
		addMeta("truncated", "true")
	}

	var extraParts []string
	if ev.TargetExtra != "" && ev.TargetPath != "" {
		extraParts = append(extraParts, ev.TargetExtra)
	}
	if tag != "" {
		extraParts = append(extraParts, "[#"+tag+"]")
	}
	extraParts = append(extraParts, fmt.Sprintf("(%d lines · %s)", total, formatHumanBytes(int64(len(bodyText)))))
	if folded {
		extraParts = append(extraParts, "[folded]")
	}
	if truncated {
		extraParts = append(extraParts, "[truncated]")
	}

	badge := ""
	badgeTone := ""
	if fromCache {
		badge = "cached"
		badgeTone = "dim"
	}

	title := ""
	titlePath := ev.TargetPath
	if titlePath == "" {
		title = ev.TargetExtra
		if title == "" {
			title = "read_file"
		}
	}

	titleExtra := strings.Join(extraParts, " ")
	if titlePath != "" && strings.HasPrefix(titleExtra, ":") {
		// Keep ":45-62" attached directly to path without leading space.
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
		return
	}
	ev.Body = &LiveBody{
		Title:      title,
		TitlePath:  titlePath,
		TitleExtra: " " + titleExtra,
		Badge:      badge,
		BadgeTone:  badgeTone,
		Kind:       "code",
		Lines:      lines,
		TotalLines: total,
	}
}

func populateBatchReadLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	maskForPath func(string, string) string,
	addMeta func(string, string),
) {
	reqs, _ := parsedArgs["requests"].([]any)
	res, hasRes := outcome.LiveMeta.(search.BatchReadResult)

	totalItems := len(reqs)
	if hasRes && len(res.Items) > totalItems {
		totalItems = len(res.Items)
	}
	ev.Count = totalItems
	if totalItems > 0 {
		addMeta("items", strconv.Itoa(totalItems))
	}

	for i := 0; i < totalItems; i++ {
		var rawReq map[string]any
		if i < len(reqs) {
			rawReq, _ = reqs[i].(map[string]any)
		}
		var item search.BatchItemResult
		if hasRes && i < len(res.Items) {
			item = res.Items[i]
		}
		kind := item.Kind
		if kind == "" && rawReq != nil {
			kind, _ = rawReq["kind"].(string)
		}
		badge := fmt.Sprintf("[%d/%d] %s", i+1, totalItems, kind)

		entry := LiveEntry{
			Badge: badge,
			Tone:  "cyan",
		}
		if item.Error != "" {
			entry.Tone = "red"
		} else if item.Deduplicated {
			entry.Tone = "dim"
		} else if item.Truncated {
			entry.Tone = "yellow"
		}

		switch kind {
		case "read":
			rawPath, _ := rawReq["path"].(string)
			absP, sel := resolveArgPath(rawPath)
			if item.ReadMeta != nil && item.ReadMeta.CanonicalPath != "" {
				absP = item.ReadMeta.CanonicalPath
			}
			entry.Path = absP
			if absP == "" {
				entry.Label = mask(rawPath)
			} else if sel != "" {
				entry.Label = sel
			}

			var details []string
			if item.ReadMeta != nil {
				if item.ReadMeta.Tag != "" {
					details = append(details, "[#"+item.ReadMeta.Tag+"]")
				}
				if item.ReadMeta.FromCache {
					details = append(details, "(cached)")
				}
			}
			bodyLines := stripHashlineHeaderLine(splitRawLines(maskForPath(absP, item.Output)))
			if len(bodyLines) > 0 && item.Error == "" && !item.Deduplicated {
				details = append(details, fmt.Sprintf("(%d lines)", len(bodyLines)))
				entry.Snippet = previewBatchReadLines(bodyLines, batchReadPreviewLine)
			}
			if item.Deduplicated {
				details = append(details, fmt.Sprintf("(dup of #%d)", item.DuplicateOf))
			}
			if item.Truncated {
				details = append(details, "[truncated]")
			}
			if item.Error != "" {
				details = append(details, "[error: "+mask(firstLineCompact(item.Error, 80))+"]")
			}
			entry.Detail = strings.Join(details, " ")

		case "grep":
			entry.Tone = "magenta"
			if item.Error != "" {
				entry.Tone = "red"
			}
			pat, _ := rawReq["pattern"].(string)
			subPath, _ := rawReq["path"].(string)
			incGlob, _ := rawReq["include_glob"].(string)
			label := fmt.Sprintf("%q", mask(truncateRunes(strings.TrimSpace(pat), 60)))
			if strings.TrimSpace(subPath) != "" {
				if absP, _ := resolveArgPath(subPath); absP != "" {
					entry.Path = absP
					label += " in"
				} else {
					label += " in " + strings.TrimSpace(subPath)
				}
			}
			entry.Label = label

			var details []string
			if strings.TrimSpace(incGlob) != "" {
				details = append(details, fmt.Sprintf("[glob=%s]", strings.TrimSpace(incGlob)))
			}
			if item.GrepMeta != nil {
				details = append(details, fmt.Sprintf("(%d matches · %d files)", item.GrepMeta.MatchCount, item.GrepMeta.FileCount))
				for _, f := range item.GrepMeta.Files {
					child := LiveEntry{
						Path:   f.AbsPath,
						Detail: fmt.Sprintf("(%d)", f.MatchCount),
					}
					if f.IsArtifact || f.AbsPath == "" {
						child.Path = ""
						child.Label = f.DisplayPath
					}
					for mi, m := range f.Matches {
						if mi >= batchGrepPreviewLine {
							break
						}
						child.Snippet = append(child.Snippet, fmt.Sprintf("%d: %s", m.Line, maskForPath(f.AbsPath, truncateRunes(strings.TrimSpace(m.Text), maxLiveSnippetRunes))))
					}
					entry.Children = append(entry.Children, child)
				}
			}
			if item.Deduplicated {
				details = append(details, fmt.Sprintf("(dup of #%d)", item.DuplicateOf))
			}
			if item.Truncated {
				details = append(details, "[truncated]")
			}
			if item.Error != "" {
				details = append(details, "[error: "+mask(firstLineCompact(item.Error, 80))+"]")
			}
			entry.Detail = strings.Join(details, " ")

		case "glob":
			pat, _ := rawReq["pattern"].(string)
			subPath, _ := rawReq["path"].(string)
			label := fmt.Sprintf("%q", mask(truncateRunes(strings.TrimSpace(pat), 60)))
			if strings.TrimSpace(subPath) != "" {
				if absP, _ := resolveArgPath(subPath); absP != "" {
					entry.Path = absP
					label += " in"
				} else {
					label += " in " + strings.TrimSpace(subPath)
				}
			}
			entry.Label = label

			var details []string
			if item.GlobMeta != nil {
				details = append(details, fmt.Sprintf("(%d files)", len(item.GlobMeta.Matches)))
				for _, m := range item.GlobMeta.Matches {
					absMatch := m
					if item.GlobMeta.RootAbs != "" && !filepath.IsAbs(m) {
						absMatch = filepath.Join(item.GlobMeta.RootAbs, filepath.FromSlash(m))
					}
					entry.Children = append(entry.Children, LiveEntry{Path: absMatch})
				}
			}
			if item.Deduplicated {
				details = append(details, fmt.Sprintf("(dup of #%d)", item.DuplicateOf))
			}
			if item.Error != "" {
				details = append(details, "[error: "+mask(firstLineCompact(item.Error, 80))+"]")
			}
			entry.Detail = strings.Join(details, " ")

		default:
			entry.Label = mask(item.Label)
			if item.Error != "" {
				entry.Detail = "[error: " + mask(firstLineCompact(item.Error, 80)) + "]"
			}
		}

		ev.Entries = append(ev.Entries, entry)
	}
}

func populateGrepLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	maskForPath func(string, string) string,
	addMeta func(string, string),
) {
	if pat, ok := parsedArgs["pattern"].(string); ok {
		ev.Pattern = mask(truncateRunes(strings.TrimSpace(pat), 80))
	}
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
	} else {
		ev.TargetPath = ev.Workspace
	}

	var opts []string
	if g, ok := parsedArgs["include_glob"].(string); ok && strings.TrimSpace(g) != "" {
		opts = append(opts, "glob="+strings.TrimSpace(g))
	}
	if ic, ok := parsedArgs["ignore_case"].(bool); ok && ic {
		opts = append(opts, "-i")
	}
	if c, ok := numericArg(parsedArgs["context"]); ok && c > 0 {
		opts = append(opts, fmt.Sprintf("-C%d", c))
	}
	filesOnly, _ := parsedArgs["files_only"].(bool)
	if filesOnly {
		opts = append(opts, "files_only")
	}
	if sk, ok := numericArg(parsedArgs["skip"]); ok && sk > 0 {
		opts = append(opts, fmt.Sprintf("skip=%d", sk))
	}

	if res, ok := outcome.LiveMeta.(search.GrepResult); ok && !outcome.IsError {
		if res.UsedRipgrep {
			opts = append(opts, "rg")
		} else {
			opts = append(opts, "go")
		}
		if len(opts) > 0 {
			addMeta("opts", strings.Join(opts, " "))
		}
		addMeta("matches", strconv.Itoa(res.MatchCount))
		addMeta("files", strconv.Itoa(res.FileCount))
		if res.Truncated {
			addMeta("truncated", "true")
		}

		for _, f := range res.Files {
			detail := fmt.Sprintf("(%d match)", f.MatchCount)
			if f.MatchCount != 1 {
				detail = fmt.Sprintf("(%d matches)", f.MatchCount)
			}
			entry := LiveEntry{
				Path:   f.AbsPath,
				Detail: detail,
			}
			if f.IsArtifact || f.AbsPath == "" {
				entry.Path = ""
				entry.Label = f.DisplayPath
			}
			if !filesOnly && len(f.Matches) > 0 {
				for _, m := range f.Matches {
					entry.Snippet = append(entry.Snippet, fmt.Sprintf("%d: %s", m.Line, maskForPath(f.AbsPath, truncateRunes(strings.TrimSpace(m.Text), maxLiveSnippetRunes))))
				}
			}
			ev.Entries = append(ev.Entries, entry)
		}
		if len(res.Files) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{
				Tone:  "dim",
				Label: "(no matches)",
			})
		}
		return
	}

	if len(opts) > 0 {
		addMeta("opts", strings.Join(opts, " "))
	}
}

func populateGlobLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	if pat, ok := parsedArgs["pattern"].(string); ok {
		ev.Pattern = mask(truncateRunes(strings.TrimSpace(pat), 80))
	}
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
	} else {
		ev.TargetPath = ev.Workspace
	}

	if res, ok := outcome.LiveMeta.(search.GlobResult); ok && !outcome.IsError {
		if res.BaseAbs != "" {
			ev.TargetPath = res.BaseAbs
		}
		addMeta("files", strconv.Itoa(len(res.Matches)))
		if res.Total > len(res.Matches) {
			addMeta("total", strconv.Itoa(res.Total))
		}
		if res.Partial {
			addMeta("partial", "true")
		}
		for _, m := range res.Matches {
			absMatch := m
			if res.RootAbs != "" && !filepath.IsAbs(m) {
				absMatch = filepath.Join(res.RootAbs, filepath.FromSlash(m))
			}
			ev.Entries = append(ev.Entries, LiveEntry{Path: absMatch})
		}
		if len(res.Matches) == 0 {
			ev.Entries = append(ev.Entries, LiveEntry{
				Tone:  "dim",
				Label: "(no matches)",
			})
		}
	}
}

func populateListDirLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
	} else {
		ev.TargetPath = ev.Workspace
	}
	if hidden, ok := parsedArgs["include_hidden"].(bool); ok && hidden {
		addMeta("hidden", "true")
	}

	if res, ok := outcome.LiveMeta.(search.ListDirResult); ok && !outcome.IsError {
		if res.AbsPath != "" {
			ev.TargetPath = res.AbsPath
		}
		addMeta("dirs", strconv.Itoa(res.Dirs))
		addMeta("files", strconv.Itoa(res.Files))
		if res.Truncated {
			addMeta("total", strconv.Itoa(res.Total))
		}
		for _, ent := range res.Entries {
			if ent.IsDir {
				ev.Entries = append(ev.Entries, LiveEntry{
					Badge: "dir",
					Tone:  "cyan",
					Label: mask(ent.Name) + "/",
				})
				continue
			}
			detail := ""
			if ent.Size >= 0 {
				detail = "(" + formatHumanBytes(ent.Size) + ")"
			}
			ev.Entries = append(ev.Entries, LiveEntry{
				Label:  mask(ent.Name),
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

func populateTreeLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
	} else {
		ev.TargetPath = ev.Workspace
	}

	if res, ok := outcome.LiveMeta.(search.TreeResult); ok && !outcome.IsError {
		if res.AbsPath != "" {
			ev.TargetPath = res.AbsPath
		}
		addMeta("depth", strconv.Itoa(res.Depth))
		addMeta("entries", strconv.Itoa(res.Nodes))
		if res.Truncated {
			addMeta("truncated", "true")
		}
		lines, total := capLiveLines(splitRawLines(mask(res.Output)))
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

func populateExecLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	durationMs int64,
	mask func(string) string,
	addMeta func(string, string),
) {
	rawCmd, _ := parsedArgs["cmd"].(string)
	maskedCmd := mask(strings.TrimSpace(rawCmd))
	if maskedCmd != "" {
		ev.Command = firstLineCompact(maskedCmd, 120)
	}
	if sh, ok := parsedArgs["shell"].(string); ok && strings.TrimSpace(sh) != "" {
		addMeta("shell", strings.TrimSpace(sh))
	}
	if rawMode, ok := parsedArgs["raw"].(bool); ok && rawMode {
		addMeta("raw", "true")
	}
	ev.TargetPath = ev.Workspace

	var execRes execmgr.ExecResult
	hasExec := false
	if em, ok := outcome.LiveMeta.(tools.ExecLiveMeta); ok {
		if em.Workdir != "" {
			ev.TargetPath = em.Workdir
		}
		execRes = em.Result
		hasExec = true
	} else if r, ok := outcome.Structured.(execmgr.ExecResult); ok {
		execRes = r
		hasExec = true
	}

	if !hasExec || outcome.IsError {
		return
	}

	badge, badgeTone := formatExecBadge(execRes, durationMs, addMeta)
	rawOut := mask(execRes.Output)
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

func populateWriteStdinLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	durationMs int64,
	mask func(string) string,
	addMeta func(string, string),
) {
	sidStr := ""
	if sid, ok := numericArg(parsedArgs["session_id"]); ok && sid > 0 {
		sidStr = strconv.Itoa(sid)
		ev.TargetExtra = "s_" + sidStr
		addMeta("session", "s_"+sidStr)
	}
	chars, _ := parsedArgs["chars"].(string)
	if chars != "" {
		addMeta("input", strconv.Quote(truncateRunes(mask(chars), 40)))
	}
	if fk, ok := parsedArgs["force_kill"].(bool); ok && fk {
		addMeta("force_kill", "true")
	}

	var execRes execmgr.ExecResult
	hasExec := false
	if em, ok := outcome.LiveMeta.(tools.ExecLiveMeta); ok {
		execRes = em.Result
		hasExec = true
	} else if r, ok := outcome.Structured.(execmgr.ExecResult); ok {
		execRes = r
		hasExec = true
	}
	if !hasExec || outcome.IsError {
		return
	}

	badge, badgeTone := formatExecBadge(execRes, durationMs, addMeta)
	title := "stdin -> s_" + sidStr
	if chars != "" {
		title += fmt.Sprintf(" (%s)", strconv.Quote(truncateRunes(mask(chars), 40)))
	} else {
		title += " (poll)"
	}
	lines, total := capLiveLines(splitRawLines(mask(execRes.Output)))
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

func formatExecBadge(res execmgr.ExecResult, durationMs int64, addMeta func(string, string)) (badge, tone string) {
	if res.Exited {
		code := 0
		if res.ExitCode != nil {
			code = *res.ExitCode
		}
		addMeta("exit", strconv.Itoa(code))
		if code == 0 {
			return fmt.Sprintf("exit 0 · %dms", durationMs), "green"
		}
		return fmt.Sprintf("exit %d · %dms", code, durationMs), "red"
	}
	addMeta("state", "running")
	if res.SessionID > 0 {
		addMeta("sid", fmt.Sprintf("s_%d", res.SessionID))
		return fmt.Sprintf("running · s_%d", res.SessionID), "yellow"
	}
	return "running", "yellow"
}

func populateGitStatusLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	ev.TargetPath = ev.Workspace
	if gm, ok := outcome.LiveMeta.(tools.GitLiveMeta); ok && gm.RepoRoot != "" {
		ev.TargetPath = gm.RepoRoot
	} else if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, _ = resolveArgPath(p)
	}
	if outcome.IsError {
		return
	}

	branch := ""
	dirty := 0
	for _, raw := range splitRawLines(mask(outcome.Text)) {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			b := strings.TrimPrefix(line, "## ")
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
		addMeta("branch", branch)
	}
	if dirty > 0 {
		addMeta("dirty", strconv.Itoa(dirty))
	} else {
		addMeta("clean", "true")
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

func populateGitLogLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	ev.TargetPath = ev.Workspace
	if gm, ok := outcome.LiveMeta.(tools.GitLiveMeta); ok && gm.RepoRoot != "" {
		ev.TargetPath = gm.RepoRoot
	} else if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, _ = resolveArgPath(p)
	}
	if outcome.IsError {
		return
	}

	oneline := true
	if ol, ok := parsedArgs["oneline"].(bool); ok {
		oneline = ol
	}
	raw := mask(outcome.Text)
	if oneline {
		lines := splitNonEmptyLines(raw)
		addMeta("count", strconv.Itoa(len(lines)))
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
	lines, total := capLiveLines(splitRawLines(raw))
	addMeta("lines", strconv.Itoa(total))
	ev.Body = &LiveBody{
		Title:      "git_log",
		TitlePath:  ev.TargetPath,
		TitleExtra: fmt.Sprintf(" (%d lines)", total),
		Kind:       "text",
		Lines:      lines,
		TotalLines: total,
	}
}

func populateShowDiffLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	ev.TargetPath = ev.Workspace
	since := "last_diff"
	if gm, ok := outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		if gm.Since != "" {
			since = gm.Since
		}
	}
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, _ = resolveArgPath(p)
	}
	addMeta("since", since)
	if outcome.IsError {
		return
	}
	rawLines := splitRawLines(mask(outcome.Text))
	diffFiles := 0
	for _, ln := range rawLines {
		if strings.HasPrefix(ln, "diff --git ") {
			diffFiles++
		}
	}
	if diffFiles > 0 {
		addMeta("files", strconv.Itoa(diffFiles))
	}
	lines, total := capLiveLines(rawLines)
	if total == 0 {
		lines = []string{"(no changes)"}
		total = 1
	}
	addMeta("lines", strconv.Itoa(total))
	ev.Body = &LiveBody{
		Title:      "diff",
		TitlePath:  ev.TargetPath,
		TitleExtra: fmt.Sprintf(" (since=%s · %d lines)", since, total),
		Kind:       "diff",
		Lines:      lines,
		TotalLines: total,
	}
}

func populateGitCommitLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	ev.TargetPath = ev.Workspace
	var committedPaths []string
	if gm, ok := outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		committedPaths = gm.Paths
	} else if wd, ok := parsedArgs["workdir"].(string); ok && strings.TrimSpace(wd) != "" {
		ev.TargetPath, _ = resolveArgPath(wd)
	}
	if sa, ok := parsedArgs["stage_all"].(bool); ok && sa {
		addMeta("stage_all", "true")
	}
	if msg, ok := parsedArgs["message"].(string); ok && strings.TrimSpace(msg) != "" {
		ev.TargetExtra = mask(firstLineCompact(msg, 72))
	}
	if outcome.IsError {
		return
	}
	if m := gitCommitHashRE.FindStringSubmatch(outcome.Text); len(m) == 2 {
		addMeta("commit", m[1])
	}
	if len(committedPaths) > 0 {
		addMeta("files", strconv.Itoa(len(committedPaths)))
		for _, p := range committedPaths {
			full := p
			if ev.TargetPath != "" && !filepath.IsAbs(p) {
				full = filepath.Join(ev.TargetPath, filepath.FromSlash(p))
			}
			ev.Entries = append(ev.Entries, LiveEntry{Badge: "file", Tone: "green", Path: full})
		}
	}
	for _, ln := range splitNonEmptyLines(mask(outcome.Text)) {
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: "git",
			Tone:  "cyan",
			Label: truncateRunes(ln, 140),
		})
	}
}

func populateGitPushLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	ev.TargetPath = ev.Workspace
	remote := "origin"
	branch := ""
	if gm, ok := outcome.LiveMeta.(tools.GitLiveMeta); ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		if gm.Remote != "" {
			remote = gm.Remote
		}
		branch = gm.Branch
	} else {
		if wd, ok := parsedArgs["workdir"].(string); ok && strings.TrimSpace(wd) != "" {
			ev.TargetPath, _ = resolveArgPath(wd)
		}
		if rm, ok := parsedArgs["remote"].(string); ok && strings.TrimSpace(rm) != "" {
			remote = strings.TrimSpace(rm)
		}
		if br, ok := parsedArgs["branch"].(string); ok && strings.TrimSpace(br) != "" {
			branch = strings.TrimSpace(br)
		}
	}
	addMeta("remote", remote)
	if branch != "" {
		addMeta("branch", branch)
	}
	if !outcome.IsError {
		outLines := splitNonEmptyLines(mask(outcome.Text))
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

func populateLSPLive(
	ev *ToolLiveEvent,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	resolveArgPath func(string) (string, string),
	mask func(string) string,
	addMeta func(string, string),
) {
	if act, ok := parsedArgs["action"].(string); ok {
		ev.Action = strings.TrimSpace(act)
	}
	if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
		ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
	}
	if lm, ok := outcome.LiveMeta.(tools.LSPLiveMeta); ok && lm.AbsPath != "" {
		ev.TargetPath = lm.AbsPath
	}
	if lineNum, ok := numericArg(parsedArgs["line"]); ok && lineNum > 0 {
		ev.TargetExtra = fmt.Sprintf(":%d", lineNum)
	}
	if sym, ok := parsedArgs["symbol"].(string); ok && strings.TrimSpace(sym) != "" {
		addMeta("symbol", mask(strings.TrimSpace(sym)))
	}
	if nn, ok := parsedArgs["new_name"].(string); ok && strings.TrimSpace(nn) != "" {
		addMeta("new_name", mask(strings.TrimSpace(nn)))
	}
	if q, ok := parsedArgs["query"].(string); ok && strings.TrimSpace(q) != "" {
		addMeta("query", mask(strings.TrimSpace(q)))
	}
	if applyFlag, ok := parsedArgs["apply"].(bool); ok && applyFlag {
		addMeta("apply", "true")
	}
	if outcome.IsError {
		return
	}

	raw := mask(outcome.Text)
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

	if len(outcome.Diffs) > 0 {
		// Rename/code_actions with apply=true already emit rich diff cards.
		addMeta("applied", strconv.Itoa(len(outcome.Diffs)))
		return
	}

	lines := splitNonEmptyLines(raw)
	addMeta("results", strconv.Itoa(len(lines)))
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

func populateRecallLive(ev *ToolLiveEvent, text string, mask func(string) string, addMeta func(string, string)) {
	lines := splitNonEmptyLines(mask(text))
	addMeta("lines", strconv.Itoa(len(lines)))
	for _, ln := range lines {
		ev.Entries = append(ev.Entries, LiveEntry{Label: truncateRunes(ln, 140)})
	}
}

func populateUpdatePlanLive(ev *ToolLiveEvent, parsedArgs map[string]any, mask func(string) string, addMeta func(string, string)) {
	if expl, ok := parsedArgs["explanation"].(string); ok && strings.TrimSpace(expl) != "" {
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: "note",
			Tone:  "cyan",
			Label: mask(firstLineCompact(expl, 140)),
		})
	}
	rawPlan, ok := parsedArgs["plan"].([]any)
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
			Label: mask(firstLineCompact(step, 140)),
		})
	}
	addMeta("done", strconv.Itoa(done))
	if inProg > 0 {
		addMeta("in_progress", strconv.Itoa(inProg))
	}
	if pend > 0 {
		addMeta("pending", strconv.Itoa(pend))
	}
}

func populateListProjectsLive(ev *ToolLiveEvent, r *Runtime, parsedArgs map[string]any, text string, mask func(string) string, addMeta func(string, string)) {
	if q, ok := parsedArgs["query"].(string); ok && strings.TrimSpace(q) != "" {
		ev.Pattern = mask(truncateRunes(strings.TrimSpace(q), 80))
	}
	lines := splitNonEmptyLines(mask(text))
	parsedProjects := 0
	sawEmptyNotice := false
	for _, ln := range lines {
		if strings.HasPrefix(ln, "Projects (") {
			continue
		}
		if strings.HasPrefix(ln, "... truncated") {
			addMeta("truncated", "true")
			continue
		}
		if strings.TrimSpace(ln) == "(no matching projects found)" {
			sawEmptyNotice = true
			ev.Entries = append(ev.Entries, LiveEntry{Tone: "dim", Label: "(no matching projects found)"})
			continue
		}
		active := strings.HasPrefix(ln, "* ")
		rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(ln, "* "), "  "))
		badge := "repo"
		tone := "cyan"
		if active {
			badge = "active"
			tone = "green"
		}
		ev.Entries = append(ev.Entries, LiveEntry{
			Badge: badge,
			Tone:  tone,
			Label: truncateRunes(rest, 160),
		})
		parsedProjects++
	}
	if parsedProjects > 0 || sawEmptyNotice {
		ev.Count = parsedProjects
		return
	}
	if r != nil && r.workspace != nil {
		mounts := r.workspace.Mounts()
		activeRoot := r.ActiveRoot()
		ev.Count = len(mounts)
		for _, m := range mounts {
			badge := ""
			tone := ""
			if m.Root == activeRoot {
				badge = "[active]"
				tone = "green"
			}
			ev.Entries = append(ev.Entries, LiveEntry{
				Badge:  badge,
				Tone:   tone,
				Path:   m.Root,
				Detail: m.Alias,
			})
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

func populateSkillsListLive(ev *ToolLiveEvent, text string, mask func(string) string) {
	lines := splitNonEmptyLines(mask(text))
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
