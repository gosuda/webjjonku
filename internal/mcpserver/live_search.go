package mcpserver

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"gosuda.org/webjjonku/internal/search"
)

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

func (ev *liveEventBuilder) grepOptions() ([]string, bool) {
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
	return opts, filesOnly
}

func (ev *liveEventBuilder) populateGrep() {
	ev.Pattern = ev.searchPattern()
	ev.setTargetPath(ev.Workspace)

	opts, filesOnly := ev.grepOptions()

	res, ok := ev.outcome.LiveMeta.(search.GrepResult)
	if !ok || ev.outcome.IsError {
		ev.addMeta("opts", strings.Join(opts, " "))
		return
	}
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
