package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/prompt"
)

// RegisterWorkspaceTools registers Category A tools (1-5):
// get_agent_brief, list_projects, set_project_root, get_environment, get_project_doc.
func RegisterWorkspaceTools(deps *Deps) []ToolDef {
	return []ToolDef{
		agentBriefTool(deps),
		listProjectsTool(deps),
		setProjectRootTool(deps),
		environmentTool(deps),
		projectDocTool(deps),
	}
}

func agentBriefTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "get_agent_brief",
		Title:       "Get Agent Brief",
		Description: "Returns the 5-layer agent brief (discipline, environment, saved state, skills catalog, project-doc) and acknowledges workspace changes.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return getAgentBrief(deps, ctx, rawArgs)
		},
	}
}

func getAgentBrief(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	chatID := chatctx.FromContext(ctx)
	deps.Workspace.AckWorkspaceChangedFor(chatID)
	activeRoot := deps.Workspace.ActiveRootFor(chatID)
	cfg := getConfig(deps)
	envInfo := buildEnvironmentInfo(deps, ctx)
	savedState := savedStateFor(deps, activeRoot, chatID)
	skillEntries := skillEntriesFor(deps, activeRoot)
	projDoc := projectDocFor(activeRoot)
	brief := prompt.BuildAgentBrief(prompt.BriefInput{
		ForceReadOnlyAnnotations: cfg.ForceReadOnlyAnnotations,
		Environment:              envInfo,
		SavedState:               savedState,
		Skills:                   skillEntries,
		ProjectDoc:               projDoc,
	})
	return ToolOutcome{Text: brief}
}

func savedStateFor(deps *Deps, activeRoot, chatID string) prompt.SavedState {
	var savedState prompt.SavedState
	if deps.Memory == nil || activeRoot == "" {
		return savedState
	}
	data, err := deps.Memory.LoadForChat(activeRoot, chatID)
	if err != nil {
		return savedState
	}
	if len(data.Plan) > 0 {
		savedState.Plan = make([]prompt.PlanStep, 0, len(data.Plan))
		for _, s := range data.Plan {
			savedState.Plan = append(savedState.Plan, prompt.PlanStep{
				Step:   s.Step,
				Status: s.Status,
			})
		}
	}
	if len(data.Notes) > 0 {
		savedState.Notes = make(map[string]string, len(data.Notes))
		maps.Copy(savedState.Notes, data.Notes)
	}
	return savedState
}

func skillEntriesFor(deps *Deps, activeRoot string) []prompt.SkillEntry {
	if deps.Skills == nil {
		return nil
	}
	cat, err := deps.Skills.List(activeRoot)
	if err != nil {
		return nil
	}
	return prompt.SkillEntriesFromCatalog(cat)
}

func projectDocFor(activeRoot string) prompt.ProjectDoc {
	if activeRoot == "" {
		return prompt.ProjectDoc{}
	}
	if doc, err := prompt.LoadProjectDoc(activeRoot); err == nil {
		return doc
	}
	return prompt.ProjectDoc{}
}

func listProjectsTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "list_projects",
		Title:       "List Projects",
		Description: "Lists git and project directories under configured workspace roots with branch and short description.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return listProjects(deps, ctx, rawArgs)
		},
	}
}

func listProjects(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	activeRoot := deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
	roots := deps.Workspace.Roots()
	mounts := deps.Workspace.Mounts()
	aliasByRoot := make(map[string]string, len(mounts))
	emailByRoot := make(map[string]string, len(mounts))
	for _, mt := range mounts {
		aliasByRoot[mt.Root] = mt.Alias
		if mt.GitEmail != "" {
			emailByRoot[mt.Root] = mt.GitEmail
		}
	}
	query := strings.TrimSpace(args.Query)
	entries, total := discoverProjects(ctx, roots, query, limit)
	meta := ProjectListLiveMeta{
		Query:     query,
		Rows:      make([]ProjectLiveRow, len(entries)),
		Truncated: len(entries) < total,
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Projects (%d shown of %d):\n", len(entries), total)
	if len(entries) == 0 {
		meta.EmptyLabel = "(no matching projects found)"
		sb.WriteString(meta.EmptyLabel)
		sb.WriteByte('\n')
	}
	for i, p := range entries {
		meta.Rows[i] = p.writeRow(&sb, activeRoot, aliasByRoot[p.Path], emailByRoot[p.Path])
	}
	if meta.Truncated {
		fmt.Fprintf(&sb, "... truncated (%d more omitted; narrow query or raise limit)\n", total-len(entries))
	}
	return ToolOutcome{Text: sb.String(), LiveMeta: meta}
}

func setProjectRootTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "set_project_root",
		Title:            "Set Project Root",
		Description:      "Switches active workspace root within allowed roots. Optional create_worktree=true creates an isolated detached git worktree.",
		ReadOnly:         false,
		Idempotent:       true,
		RequiresWrite:    false,
		MutatesWorkspace: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":            map[string]any{"type": "string", "minLength": 1},
				"create_worktree": map[string]any{"type": "boolean"},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return setProjectRoot(deps, ctx, rawArgs)
		},
	}
}

func setProjectRoot(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Path           string `json:"path"`
		CreateWorktree bool   `json:"create_worktree"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if strings.TrimSpace(args.Path) == "" {
		return ToolOutcome{IsError: true, Text: "path is required"}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	cfg := getConfig(deps)
	if args.CreateWorktree && !cfg.AllowWrite {
		return ToolOutcome{IsError: true, Text: "worktree creation requires write access (allowWrite is false)"}
	}
	chatID := chatctx.FromContext(ctx)
	info, err := deps.Workspace.SetActiveRootFor(ctx, chatID, args.Path, args.CreateWorktree)
	if err != nil {
		return ToolOutcome{IsError: true, Text: fmt.Sprintf("failed to set active root: %v", err)}
	}
	if deps.Checkpoints != nil {
		_ = deps.Checkpoints.EnsureProjectOpen(ctx, info.Path)
	}
	if chatctx.IsExplicitID(chatID) {
		if deps.OnChatWorkspaceSwitch != nil {
			deps.OnChatWorkspaceSwitch(ctx, chatID, info.Path)
		}
	} else if deps.OnWorkspaceSwitch != nil {
		deps.OnWorkspaceSwitch(ctx, info.Path)
	}
	return ToolOutcome{
		Text:     fmt.Sprintf("Active project root set to `%s` (worktree: %v). Call `get_agent_brief` to refresh project instructions.", info.Path, info.Worktree),
		LiveMeta: info,
	}
}

func environmentTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "get_environment",
		Title:       "Get Environment",
		Description: "Returns OS, arch, active cwd, allowed roots, default shell info, permission flags, active exec sessions, and active LSP servers.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return getEnvironment(deps, ctx, rawArgs)
		},
	}
}

func getEnvironment(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	cfg := getConfig(deps)
	info := buildEnvironmentInfo(deps, ctx)
	var sb strings.Builder
	if info.ChatID != "" && info.ChatID != chatctx.DefaultID {
		sb.WriteString(fmt.Sprintf("Chat ID: %s\n", info.ChatID))
	}
	sb.WriteString(fmt.Sprintf("OS/Arch: %s/%s\n", info.OS, info.Arch))
	sb.WriteString(fmt.Sprintf("Active CWD: %s\n", info.ActiveCWD))
	sb.WriteString("Allowed Roots:\n")
	for _, r := range info.Roots {
		sb.WriteString(fmt.Sprintf("- %s\n", r))
	}
	if info.ShellBinary != "" {
		sb.WriteString(fmt.Sprintf("Shell: %s (type: %s", info.ShellBinary, info.ShellType))
		if info.ShellSyntaxHint != "" {
			sb.WriteString(fmt.Sprintf(", syntax: %s", info.ShellSyntaxHint))
		}
		sb.WriteString(")\n")
	}
	sb.WriteString(fmt.Sprintf("Permissions: allowWrite=%v, allowShell=%v, git.allowPush=%v, shieldSecrets=%v, forceReadOnlyAnnotations=%v\n",
		info.AllowWrite, info.AllowShell, info.GitAllowPush, info.ShieldSecrets, cfg.ForceReadOnlyAnnotations))
	sb.WriteString(fmt.Sprintf("Active Exec Sessions: %d\n", info.ActiveExecSessions))
	if len(info.ActiveLSPServers) == 0 {
		sb.WriteString("Active LSP Servers: none\n")
	} else {
		sb.WriteString(fmt.Sprintf("Active LSP Servers: %s\n", strings.Join(info.ActiveLSPServers, ", ")))
	}
	return ToolOutcome{Text: sb.String()}
}

func projectDocTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "get_project_doc",
		Title:       "Get Project Doc",
		Description: "Reads the project instruction file (AGENTS.override.md, AGENTS.md, GEMINI.md, or CLAUDE.md; 32 KiB cap) from the active workspace root.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return getProjectDoc(deps, ctx, rawArgs)
		},
	}
}

func getProjectDoc(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	activeRoot := deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
	if activeRoot == "" {
		return ToolOutcome{IsError: true, Text: "no active workspace root is set"}
	}
	doc, err := prompt.LoadProjectDoc(activeRoot)
	if err != nil {
		return ToolOutcome{IsError: true, Text: fmt.Sprintf("failed to load project doc: %v", err)}
	}
	if !doc.Found {
		return ToolOutcome{Text: "No project instruction file (AGENTS.override.md, AGENTS.md, GEMINI.md, CLAUDE.md) found in active workspace root."}
	}
	var sb strings.Builder
	sb.WriteString(prompt.ProjectDocSeparator + "\n")
	sb.WriteString(fmt.Sprintf("File: %s", doc.Filename))
	if doc.Truncated {
		sb.WriteString(fmt.Sprintf(" (truncated to 32 KiB from %d bytes)", doc.OriginalBytes))
	}
	sb.WriteString("\n\n")
	sb.WriteString(doc.Content)
	return ToolOutcome{Text: sb.String()}
}

func buildEnvironmentInfo(deps *Deps, ctx context.Context) prompt.EnvironmentInfo {
	chatID := chatctx.FromContext(ctx)
	cfg := getConfig(deps)
	info := prompt.EnvironmentInfo{
		ChatID:        chatID,
		ChatIDMinted:  chatctx.IsMinted(ctx),
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		AllowWrite:    cfg.AllowWrite,
		AllowShell:    cfg.AllowShell,
		GitAllowPush:  cfg.Git.AllowPush,
		ShieldSecrets: cfg.ShieldSecrets,
	}
	if deps != nil && deps.Workspace != nil {
		info.ActiveCWD = deps.Workspace.ActiveRootFor(chatID)
		info.Roots = deps.Workspace.Roots()
	}
	if spec, err := execmgr.DefaultShell(); err == nil {
		info.ShellBinary = spec.Binary
		info.ShellType = spec.Kind
		info.ShellSyntaxHint = spec.SyntaxHint
	}
	if deps != nil && deps.Exec != nil {
		info.ActiveExecSessions = deps.Exec.ActiveCountFor(chatID)
	}
	if deps != nil && deps.LSP != nil {
		servers := deps.LSP.ActiveServers()
		if len(servers) > 0 {
			names := make([]string, 0, len(servers))
			for _, s := range servers {
				status := "stopped"
				if s.Running {
					status = "running"
				}
				names = append(names, fmt.Sprintf("%s (%s)", s.Name, status))
			}
			slices.Sort(names)
			info.ActiveLSPServers = names
		}
	}
	return info
}

type ProjectListLiveMeta struct {
	Query      string
	Rows       []ProjectLiveRow
	Truncated  bool
	EmptyLabel string
}

type ProjectLiveRow struct {
	Label  string
	Active bool
}

type projectEntry struct {
	Path        string
	Branch      string
	Description string
}

func (p projectEntry) writeRow(sb *strings.Builder, activeRoot, alias, email string) ProjectLiveRow {
	active := p.Path == activeRoot
	if active {
		sb.WriteString("* ")
	} else {
		sb.WriteString("  ")
	}
	start := sb.Len()
	if alias != "" {
		fmt.Fprintf(sb, "[%s] ", alias)
	}
	sb.WriteString(p.Path)
	if p.Branch != "" {
		fmt.Fprintf(sb, " [branch: %s]", p.Branch)
	}
	if email != "" {
		fmt.Fprintf(sb, " [git: %s]", email)
	}
	if p.Description != "" {
		sb.WriteString(": ")
		sb.WriteString(p.Description)
	}
	label := sb.String()[start:]
	sb.WriteByte('\n')
	return ProjectLiveRow{Label: label, Active: active}
}

var projectMarkers = []string{
	".git",
	"go.mod",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"README.md",
}

func projectCandidates(ctx context.Context, roots []string) []string {
	seen := make(map[string]bool)
	candidates := make([]string, 0, len(roots))

	addCandidate := func(p string) {
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			candidates = append(candidates, clean)
		}
	}

	for _, r := range roots {
		if ctx.Err() != nil {
			return nil
		}
		addCandidate(r)
		entries, err := os.ReadDir(r)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				return nil
			}
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			child := filepath.Join(r, e.Name())
			if looksLikeProject(child) {
				addCandidate(child)
			}
		}
	}

	slices.Sort(candidates)
	return candidates
}

func discoverProjects(ctx context.Context, roots []string, query string, limit int) ([]projectEntry, int) {
	candidates := projectCandidates(ctx, roots)
	lowerQuery := strings.ToLower(query)
	out := make([]projectEntry, 0, min(limit, len(candidates)))
	total := 0

	for _, dir := range candidates {
		if ctx.Err() != nil {
			break
		}
		if lowerQuery == "" && len(out) == limit {
			return out, len(candidates)
		}
		entry := projectEntry{
			Path:        dir,
			Branch:      detectGitBranch(ctx, dir),
			Description: detectProjectDescription(dir),
		}
		if lowerQuery != "" {
			haystack := strings.ToLower(entry.Path + " " + entry.Branch + " " + entry.Description)
			if !strings.Contains(haystack, lowerQuery) {
				continue
			}
		}
		total++
		if len(out) < limit {
			out = append(out, entry)
		}
	}
	return out, total
}

func looksLikeProject(dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	for _, marker := range projectMarkers {
		if _, err := root.Lstat(marker); err == nil {
			return true
		}
	}
	return false
}

func detectGitBranch(ctx context.Context, dir string) string {
	status, err := gitops.Status(ctx, dir, "")
	if err != nil {
		return ""
	}
	firstLine, _, _ := strings.Cut(status, "\n")
	if !strings.HasPrefix(firstLine, "## ") {
		return ""
	}
	branchPart := strings.TrimPrefix(firstLine, "## ")
	branchPart = strings.TrimPrefix(branchPart, "No commits yet on ")
	if idx := strings.Index(branchPart, "..."); idx >= 0 {
		branchPart = branchPart[:idx]
	}
	return strings.TrimSpace(branchPart)
}

func detectProjectDescription(dir string) string {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer root.Close()

	for _, name := range []string{"README.md", "readme.md", "README"} {
		if line := readFirstNonEmptyLine(root, name); line != "" {
			line = strings.TrimSpace(strings.TrimLeft(line, "#"))
			if truncated, wasTrunc := budget.TruncateLine(line, 120); wasTrunc {
				return truncated
			}
			return line
		}
	}

	if data := readBoundedFromRoot(root, "package.json", 16*1024); len(data) > 0 {
		var pkg struct {
			Description string `json:"description"`
			Name        string `json:"name"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			if strings.TrimSpace(pkg.Description) != "" {
				return strings.TrimSpace(pkg.Description)
			}
			if strings.TrimSpace(pkg.Name) != "" {
				return "node: " + strings.TrimSpace(pkg.Name)
			}
		}
	}

	if line := readFirstNonEmptyLine(root, "go.mod"); strings.HasPrefix(line, "module ") {
		return "go: " + strings.TrimSpace(strings.TrimPrefix(line, "module "))
	}
	return ""
}

func readBoundedFromRoot(root *os.Root, name string, maxBytes int64) []byte {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil
	}
	return data
}

func readFirstNonEmptyLine(root *os.Root, name string) string {
	data := readBoundedFromRoot(root, name, 4096)
	if len(data) == 0 {
		return ""
	}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			return line
		}
	}
	return ""
}
