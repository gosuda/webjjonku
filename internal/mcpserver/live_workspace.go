package mcpserver

import (
	"fmt"
	"strconv"
	"strings"

	"gosuda.org/webjjonku/internal/tools"
	"gosuda.org/webjjonku/internal/workspace"
)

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
