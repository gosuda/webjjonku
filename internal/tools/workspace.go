package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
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
		{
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

				var savedState prompt.SavedState
				if deps.Memory != nil && activeRoot != "" {
					if data, err := deps.Memory.LoadForChat(activeRoot, chatID); err == nil {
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
							for k, v := range data.Notes {
								savedState.Notes[k] = v
							}
						}
					}
				}

				var skillEntries []prompt.SkillEntry
				if deps.Skills != nil {
					if cat, err := deps.Skills.List(activeRoot); err == nil {
						skillEntries = prompt.SkillEntriesFromCatalog(cat)
					}
				}

				var projDoc prompt.ProjectDoc
				if activeRoot != "" {
					if doc, err := prompt.LoadProjectDoc(activeRoot); err == nil {
						projDoc = doc
					}
				}

				brief := prompt.BuildAgentBrief(prompt.BriefInput{
					ForceReadOnlyAnnotations: cfg.ForceReadOnlyAnnotations,
					Environment:              envInfo,
					SavedState:               savedState,
					Skills:                   skillEntries,
					ProjectDoc:               projDoc,
				})
				return ToolOutcome{Text: brief}
			},
		},
		{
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
				entries := discoverProjects(ctx, roots, activeRoot, strings.TrimSpace(args.Query))
				total := len(entries)
				truncated := false
				if len(entries) > limit {
					entries = entries[:limit]
					truncated = true
				}

				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("Projects (%d shown of %d):\n", len(entries), total))
				if len(entries) == 0 {
					sb.WriteString("(no matching projects found)\n")
				}
				for _, p := range entries {
					marker := " "
					if p.Active {
						marker = "*"
					}
					if alias := aliasByRoot[p.Path]; alias != "" {
						sb.WriteString(fmt.Sprintf("%s [%s] %s", marker, alias, p.Path))
					} else {
						sb.WriteString(fmt.Sprintf("%s %s", marker, p.Path))
					}
					if p.Branch != "" {
						sb.WriteString(fmt.Sprintf(" [branch: %s]", p.Branch))
					}
					if email := emailByRoot[p.Path]; email != "" {
						sb.WriteString(fmt.Sprintf(" [git: %s]", email))
					}
					if p.Description != "" {
						sb.WriteString(fmt.Sprintf(": %s", p.Description))
					}
					sb.WriteByte('\n')
				}
				if truncated {
					sb.WriteString(fmt.Sprintf("... truncated (%d more omitted; narrow query or raise limit)\n", total-len(entries)))
				}
				return ToolOutcome{Text: sb.String()}
			},
		},
		{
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

				return ToolOutcome{Text: fmt.Sprintf("Active project root set to `%s` (worktree: %v). Call `get_agent_brief` to refresh project instructions.", info.Path, info.Worktree)}
			},
		},
		{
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
			},
		},
		{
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
			},
		},
	}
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
			sort.Strings(names)
			info.ActiveLSPServers = names
		}
	}
	return info
}

type projectEntry struct {
	Path        string
	Branch      string
	Description string
	Active      bool
}

var projectMarkers = []string{
	".git",
	"go.mod",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"README.md",
}

func discoverProjects(ctx context.Context, roots []string, activeRoot, query string) []projectEntry {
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
		addCandidate(r)
		entries, err := os.ReadDir(r)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			child := filepath.Join(r, e.Name())
			if looksLikeProject(child) {
				addCandidate(child)
			}
		}
	}

	sort.Strings(candidates)
	lowerQuery := strings.ToLower(query)
	out := make([]projectEntry, 0, len(candidates))
	cleanActive := filepath.Clean(activeRoot)

	for _, dir := range candidates {
		if ctx.Err() != nil {
			break
		}
		entry := projectEntry{
			Path:        dir,
			Branch:      detectGitBranch(ctx, dir),
			Description: detectProjectDescription(dir),
			Active:      activeRoot != "" && filepath.Clean(dir) == cleanActive,
		}
		if lowerQuery != "" {
			haystack := strings.ToLower(entry.Path + " " + entry.Branch + " " + entry.Description)
			if !strings.Contains(haystack, lowerQuery) {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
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

	// Try README.md first line.
	for _, name := range []string{"README.md", "readme.md", "README"} {
		if line := readFirstNonEmptyLine(root, name); line != "" {
			line = strings.TrimSpace(strings.TrimLeft(line, "#"))
			if truncated, wasTrunc := budget.TruncateLine(line, 120); wasTrunc {
				return truncated
			}
			return line
		}
	}

	// Fallback to package.json description.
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

	// Fallback to go.mod module line.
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
