package mcpserver

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/tools"
)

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

func (ev *liveEventBuilder) gitMetaTarget() (tools.GitLiveMeta, bool) {
	ev.TargetPath = ev.Workspace
	gm, ok := ev.outcome.LiveMeta.(tools.GitLiveMeta)
	if ok {
		if gm.RepoRoot != "" {
			ev.TargetPath = gm.RepoRoot
		}
		return gm, true
	}
	if wd, wdOk := ev.args["workdir"].(string); wdOk && strings.TrimSpace(wd) != "" {
		ev.TargetPath, _ = ev.resolvePath(wd)
	}
	return tools.GitLiveMeta{}, false
}

func gitStatusBranch(line string) (string, bool) {
	after, ok := strings.CutPrefix(line, "## ")
	if !ok {
		return "", false
	}
	branch, _, _ := strings.Cut(after, "...")
	return strings.TrimSpace(branch), true
}

func gitStatusTone(code string) string {
	switch {
	case code == "??" || strings.Contains(code, "A"):
		return "green"
	case strings.Contains(code, "D"):
		return "red"
	default:
		return "yellow"
	}
}

func (ev *liveEventBuilder) gitStatusEntry(line string) (LiveEntry, bool) {
	if len(line) < 3 || line[2] != ' ' {
		return LiveEntry{}, false
	}
	code := strings.TrimSpace(line[:2])
	relFile := strings.TrimSpace(line[3:])
	entry := LiveEntry{Badge: code, Tone: gitStatusTone(code)}
	if ev.TargetPath != "" && !strings.Contains(relFile, " -> ") {
		entry.Path = filepath.Join(ev.TargetPath, filepath.FromSlash(relFile))
	} else {
		entry.Label = relFile
	}
	return entry, true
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
		if b, ok := gitStatusBranch(line); ok {
			branch = b
			continue
		}
		if entry, ok := ev.gitStatusEntry(line); ok {
			dirty++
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
	gm, ok := ev.gitMetaTarget()
	if gm.PathFilter != "" {
		ev.TargetPath = filepath.Join(gm.RepoRoot, filepath.FromSlash(gm.PathFilter))
	} else if !ok && ev.runtime != nil && ev.runtime.workspace != nil {
		workspaceRef, _ := ev.args["workspace"].(string)
		path, _ := ev.args["path"].(string)
		ev.TargetPath = ""
		if resolved, err := ev.runtime.workspace.ResolvePathInWorkspaceFor(ev.ChatID, workspaceRef, cmp.Or(path, ".")); err == nil {
			ev.TargetPath = resolved.AbsPath
		}
	}
	since := cmp.Or(gm.Since, "last_diff")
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

func (ev *liveEventBuilder) addCommittedPathEntries(paths []string) {
	if len(paths) == 0 {
		return
	}
	ev.addMeta("files", strconv.Itoa(len(paths)))
	for _, p := range paths {
		full := p
		if ev.TargetPath != "" && !filepath.IsAbs(p) {
			full = filepath.Join(ev.TargetPath, filepath.FromSlash(p))
		}
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "file", Tone: "green", Path: full})
	}
}

func (ev *liveEventBuilder) addGitTextEntries(text, tone string) int {
	lines := splitNonEmptyLines(ev.maskText(text))
	for _, ln := range lines {
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "git", Tone: tone, Label: truncateRunes(ln, 140)})
	}
	return len(lines)
}

func (ev *liveEventBuilder) gitPushRemoteBranch(gm tools.GitLiveMeta, hasMeta bool) (string, string) {
	remote := "origin"
	if hasMeta {
		if gm.Remote != "" {
			remote = gm.Remote
		}
		return remote, gm.Branch
	}
	branch := ""
	if rm, ok := ev.args["remote"].(string); ok && strings.TrimSpace(rm) != "" {
		remote = strings.TrimSpace(rm)
	}
	if br, ok := ev.args["branch"].(string); ok && strings.TrimSpace(br) != "" {
		branch = strings.TrimSpace(br)
	}
	return remote, branch
}

func (ev *liveEventBuilder) populateGitCommit() {
	gm, hasMeta := ev.gitMetaTarget()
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
	if hasMeta {
		ev.addCommittedPathEntries(gm.Paths)
	}
	ev.addGitTextEntries(ev.outcome.Text, "cyan")
}

func (ev *liveEventBuilder) populateGitPush() {
	gm, hasMeta := ev.gitMetaTarget()
	remote, branch := ev.gitPushRemoteBranch(gm, hasMeta)
	ev.addMeta("remote", remote)
	if branch != "" {
		ev.addMeta("branch", branch)
	}
	if ev.outcome.IsError {
		return
	}
	if ev.addGitTextEntries(ev.outcome.Text, "green") == 0 {
		target := remote
		if branch != "" {
			target += "/" + branch
		}
		ev.Entries = append(ev.Entries, LiveEntry{Badge: "pushed", Tone: "green", Label: target})
	}
}
