package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/gitops"
)

func withinBound(dir, bound string) bool {
	if bound == "" {
		return true
	}
	rel, err := filepath.Rel(bound, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func searchDir(target string) string {
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		return target
	}
	return filepath.Dir(target)
}

// findEnclosingGitRepo walks upward from absPath to rootBoundary (inclusive,
// never escaping above rootBoundary) and returns the nearest directory that
// contains a .git directory or worktree file.
func findEnclosingGitRepo(absPath, rootBoundary string) (string, bool) {
	if strings.TrimSpace(absPath) == "" {
		return "", false
	}
	target := filepath.Clean(absPath)
	bound := ""
	if strings.TrimSpace(rootBoundary) != "" {
		bound = filepath.Clean(rootBoundary)
		if !withinBound(target, bound) {
			return "", false
		}
	}
	dir := searchDir(target)
	for {
		if !withinBound(dir, bound) {
			return "", false
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		if bound != "" && dir == bound {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func slashRel(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func resolveGitPathBranch(ctx context.Context, deps *Deps, workspaceAlias, rawPath, subParam string) (string, string, error) {
	chatID := chatctx.FromContext(ctx)
	if strings.TrimSpace(workspaceAlias) != "" {
		if _, rErr := deps.Workspace.RootForWorkspaceHintFor(chatID, workspaceAlias, subParam); rErr != nil {
			return "", "", rErr
		}
	}
	resolved, rErr := deps.Workspace.ResolvePathInWorkspaceFor(chatID, workspaceAlias, rawPath)
	if rErr != nil {
		return "", "", rErr
	}
	if repoRoot, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
		if rel, ok := slashRel(repoRoot, resolved.AbsPath); ok {
			if rel == "." {
				rel = ""
			}
			return repoRoot, rel, nil
		}
	}
	return resolved.Root, resolved.RelPath, nil
}

func resolveGitWorkdirAndFilter(ctx context.Context, deps *Deps, workspaceAlias, rawPath, subParam string) (workdir, pathFilter string, err error) {
	chatID := chatctx.FromContext(ctx)
	if strings.TrimSpace(rawPath) != "" {
		return resolveGitPathBranch(ctx, deps, workspaceAlias, rawPath, subParam)
	}
	if strings.TrimSpace(workspaceAlias) != "" {
		root, rErr := deps.Workspace.RootForWorkspaceHintFor(chatID, workspaceAlias, subParam)
		if rErr != nil {
			return "", "", rErr
		}
		return root, "", nil
	}
	return deps.Workspace.ActiveRootFor(chatID), "", nil
}

func commitWorkdir(ctx context.Context, deps *Deps, workspaceAlias, workdirArg, chatID string) (string, bool, error) {
	workdir := deps.Workspace.ActiveRootFor(chatID)
	if strings.TrimSpace(workdirArg) != "" {
		wd, _, wdErr := resolveGitWorkdirAndFilter(ctx, deps, workspaceAlias, workdirArg, "workdir")
		if wdErr != nil {
			return "", false, wdErr
		}
		return wd, true, nil
	}
	if strings.TrimSpace(workspaceAlias) != "" {
		root, rErr := deps.Workspace.RootForWorkspaceHintFor(chatID, workspaceAlias, "workdir")
		if rErr != nil {
			return "", false, rErr
		}
		workdir = root
	}
	return workdir, false, nil
}

func commitPathTarget(deps *Deps, chatID, workspaceAlias, p string) (string, string, string, error) {
	resolved, err := deps.Workspace.ResolvePathInWorkspaceFor(chatID, workspaceAlias, p)
	if err != nil {
		return "", "", "", err
	}
	targetRepo := resolved.Root
	targetRel := resolved.RelPath
	if repoRoot, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
		targetRepo = repoRoot
		if rel, ok := slashRel(repoRoot, resolved.AbsPath); ok {
			targetRel = rel
		}
	}
	return targetRepo, targetRel, resolved.Root, nil
}

type commitPathsArgs struct {
	deps      *Deps
	chatID    string
	workspace string
	workdir   string
	explicit  bool
	paths     []string
}

func commitRelPaths(a commitPathsArgs) (string, []string, error) {
	workdir := a.workdir
	relPaths := make([]string, 0, len(a.paths))
	for i, p := range a.paths {
		if strings.HasPrefix(p, "-") {
			return "", nil, fmt.Errorf("invalid flag-like path: %s", p)
		}
		targetRepo, targetRel, resolvedRoot, err := commitPathTarget(a.deps, a.chatID, a.workspace, p)
		if err != nil {
			return "", nil, err
		}
		if i == 0 && !a.explicit && strings.TrimSpace(a.workspace) == "" && targetRepo != "" {
			workdir = targetRepo
		} else if i == 0 && !a.explicit && targetRepo != resolvedRoot {
			workdir = targetRepo
		} else if targetRepo != workdir {
			return "", nil, fmt.Errorf("path %q belongs to different git repository %q than %q", p, targetRepo, workdir)
		}
		relPaths = append(relPaths, targetRel)
	}
	return workdir, relPaths, nil
}

func checkCommitEmail(gitCtx context.Context, workdir string, cfg *config.Config) error {
	// Enforce profile allowedGitEmails guardrail before committing so work/personal
	// identities can never cross-contaminate repositories.
	if len(cfg.Git.AllowedGitEmails) == 0 {
		return nil
	}
	_, email := gitops.EffectiveIdentity(gitCtx, workdir)
	if !config.MatchAllowedGitEmail(email, cfg.Git.AllowedGitEmails) {
		return fmt.Errorf("git commit blocked by profile allowedGitEmails: effective git user.email %q is not in %v", email, cfg.Git.AllowedGitEmails)
	}
	return nil
}

func handleGitStatus(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Workspace string `json:"workspace"`
			Path      string `json:"path"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		workdir, pathFilter, err := resolveGitWorkdirAndFilter(ctx, deps, args.Workspace, args.Path, "path")
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		gitCtx := gitops.ContextWithEnv(ctx, deps.Workspace.EnvForPath(workdir))
		status, err := gitops.Status(gitCtx, workdir, pathFilter)
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("git status failed: %v", err)}
		}
		return ToolOutcome{Text: status, LiveMeta: GitLiveMeta{RepoRoot: workdir}}
	}
}

func handleGitLog(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Workspace string `json:"workspace"`
			Count     int    `json:"count"`
			Oneline   *bool  `json:"oneline"`
			Path      string `json:"path"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		count := args.Count
		if count <= 0 {
			count = 10
		}
		oneline := true
		if args.Oneline != nil {
			oneline = *args.Oneline
		}
		workdir, targetPath, err := resolveGitWorkdirAndFilter(ctx, deps, args.Workspace, args.Path, "path")
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		gitCtx := gitops.ContextWithEnv(ctx, deps.Workspace.EnvForPath(workdir))
		logOut, err := gitops.Log(gitCtx, workdir, count, oneline, targetPath)
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("git log failed: %v", err)}
		}
		return ToolOutcome{Text: logOut, LiveMeta: GitLiveMeta{RepoRoot: workdir, Count: count}}
	}
}

func handleShowDiff(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Workspace    string `json:"workspace"`
			Since        string `json:"since"`
			Advance      *bool  `json:"advance"`
			IncludePatch *bool  `json:"include_patch"`
			Path         string `json:"path"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		if deps.Checkpoints == nil {
			return ToolOutcome{IsError: true, Text: "checkpoint manager not initialized"}
		}
		workdir, targetPath, err := resolveGitWorkdirAndFilter(ctx, deps, args.Workspace, args.Path, "path")
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		chatID := chatctx.FromContext(ctx)
		diffSessionID := ""
		if chatctx.IsExplicitID(chatID) {
			diffSessionID = chatctx.StorageKey(chatID)
		}
		gitCtx := gitops.ContextWithEnv(ctx, deps.Workspace.EnvForPath(workdir))
		meta := GitLiveMeta{RepoRoot: workdir, PathFilter: targetPath, Since: args.Since}
		diffRes, err := deps.Checkpoints.ShowDiff(gitCtx, workdir, gitops.ShowDiffRequest{
			Since:        args.Since,
			Advance:      args.Advance,
			IncludePatch: args.IncludePatch,
			Path:         targetPath,
			SessionID:    diffSessionID,
		})
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("show diff failed: %v", err), LiveMeta: meta}
		}
		meta.Since = diffRes.Since
		return ToolOutcome{
			Text:       diffRes.Text,
			Structured: diffRes,
			LiveMeta:   meta,
		}
	}
}

func handleGitCommit(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Workspace string   `json:"workspace"`
			Workdir   string   `json:"workdir"`
			Message   string   `json:"message"`
			Paths     []string `json:"paths"`
			StageAll  bool     `json:"stage_all"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if strings.TrimSpace(args.Message) == "" {
			return ToolOutcome{IsError: true, Text: "commit message is required"}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		cfg := getConfig(deps)
		if !cfg.AllowWrite {
			return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
		}
		chatID := chatctx.FromContext(ctx)
		workdir, explicitWorkdir, err := commitWorkdir(ctx, deps, args.Workspace, args.Workdir, chatID)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		workdir, relPaths, err := commitRelPaths(commitPathsArgs{
			deps:      deps,
			chatID:    chatID,
			workspace: args.Workspace,
			workdir:   workdir,
			explicit:  explicitWorkdir,
			paths:     args.Paths,
		})
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		gitCtx := gitops.ContextWithEnv(ctx, deps.Workspace.EnvForPath(workdir))
		if err := checkCommitEmail(gitCtx, workdir, cfg); err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if deps.Checkpoints != nil {
			if err := deps.Checkpoints.RecordPreMutation(gitCtx, workdir); err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
		}
		out, err := gitops.Commit(gitCtx, workdir, gitops.CommitRequest{
			Message:  args.Message,
			Paths:    relPaths,
			StageAll: args.StageAll,
		})
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("git commit failed: %v", err)}
		}
		return ToolOutcome{Text: out, LiveMeta: GitLiveMeta{RepoRoot: workdir, Paths: relPaths}}
	}
}

func handleGitPush(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Workspace string `json:"workspace"`
			Workdir   string `json:"workdir"`
			Remote    string `json:"remote"`
			Branch    string `json:"branch"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		cfg := getConfig(deps)
		if !cfg.Git.AllowPush {
			return ToolOutcome{IsError: true, Text: "git push not allowed by configuration (git.allowPush is false)"}
		}
		remote := args.Remote
		if remote == "" {
			remote = "origin"
		}
		workdir, _, err := resolveGitWorkdirAndFilter(ctx, deps, args.Workspace, args.Workdir, "workdir")
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		gitCtx := gitops.ContextWithEnv(ctx, deps.Workspace.EnvForPath(workdir))
		out, err := gitops.Push(gitCtx, workdir, remote, args.Branch)
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("git push failed: %v", err)}
		}
		return ToolOutcome{Text: out, LiveMeta: GitLiveMeta{RepoRoot: workdir, Remote: remote, Branch: args.Branch}}
	}
}

func gitStatusTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "git_status",
		Title:       "Git Status",
		Description: "Shows git status porcelain v1 and branch info using safe non-interactive git flags.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace": map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested git repos under the active root, omit workspace and pass path instead)."},
				"path":      map[string]any{"type": "string", "description": "Relative path or nested git repository subdirectory inside the workspace."},
			},
			"additionalProperties": false,
		},
		Handler: handleGitStatus(deps),
	}
}

func gitLogTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "git_log",
		Title:       "Git Log",
		Description: "Shows git commit log with optional count (1..50, default 10), oneline format (default true), and path filter.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace": map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested git repos under the active root, omit workspace and pass path instead)."},
				"count":     map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				"oneline":   map[string]any{"type": "boolean"},
				"path":      map[string]any{"type": "string", "description": "Relative path or nested git repository subdirectory inside the workspace."},
			},
			"additionalProperties": false,
		},
		Handler: handleGitLog(deps),
	}
}

func showDiffTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "show_diff",
		Title:       "Show Diff",
		Description: "Shows incremental working-tree diff since last_diff, project_open, or git_head without mutating the repository index.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace":     map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested git repos under the active root, omit workspace and pass path instead)."},
				"since":         map[string]any{"type": "string", "enum": []string{"last_diff", "project_open", "git_head"}},
				"advance":       map[string]any{"type": "boolean", "description": "Update this chat's last_diff checkpoint for the whole repository (default true), even when path filters the output. Use false for a preview."},
				"include_patch": map[string]any{"type": "boolean", "description": "Include the patch (default true). When spilled, read the full patch from the artifact."},
				"path":          map[string]any{"type": "string", "description": "Relative path or nested git repository subdirectory inside the workspace."},
			},
			"additionalProperties": false,
		},
		Handler: handleShowDiff(deps),
	}
}

func gitCommitTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "git_commit",
		Title:            "Git Commit",
		Description:      "Validates workspace paths and profile allowedGitEmails, stages specified paths or all changes (stage_all=true), and creates a git commit.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    true,
		MutatesWorkspace: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace": map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested git repos under the active root, omit workspace and pass workdir instead)."},
				"workdir":   map[string]any{"type": "string", "description": "Relative subdirectory or nested git repository inside the workspace."},
				"message":   map[string]any{"type": "string", "minLength": 1},
				"paths":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"stage_all": map[string]any{"type": "boolean"},
			},
			"required":             []string{"message"},
			"additionalProperties": false,
		},
		Handler: handleGitCommit(deps),
	}
}

func gitPushTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "git_push",
		Title:            "Git Push",
		Description:      "Validates remote and branch refs and pushes refs/heads/<branch> to remote when git.allowPush is enabled.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    false,
		RequiresGitPush:  true,
		MutatesWorkspace: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace": map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested git repos under the active root, omit workspace and pass workdir instead)."},
				"workdir":   map[string]any{"type": "string", "description": "Relative subdirectory or nested git repository inside the workspace."},
				"remote":    map[string]any{"type": "string"},
				"branch":    map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		},
		Handler: handleGitPush(deps),
	}
}

// RegisterGitTools registers Category E tools (17-21):
// git_status, git_log, show_diff, git_commit, git_push.
func RegisterGitTools(deps *Deps) []ToolDef {
	return []ToolDef{
		gitStatusTool(deps),
		gitLogTool(deps),
		showDiffTool(deps),
		gitCommitTool(deps),
		gitPushTool(deps),
	}
}
