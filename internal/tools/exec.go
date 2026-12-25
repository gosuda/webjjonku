package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/workspace"
)

// RegisterExecTools registers Category D tools (15-16): exec_command, write_stdin.
func RegisterExecTools(deps *Deps) []ToolDef {
	return []ToolDef{execCommandTool(deps), writeStdinTool(deps)}
}

func execCommandTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "exec_command",
		Title:            "Execute Shell Command",
		Description:      "Executes a shell command with catastrophic guardrail, env scrubbing, lossless spill-before-minimize (artifact://N), and 30s session yield cap.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    false,
		RequiresShell:    true,
		MutatesWorkspace: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cmd":               map[string]any{"type": "string", "minLength": 1},
				"workspace":         map[string]any{"type": "string", "description": "Attached mount alias from list_projects (for nested subdirectories/git repos under the active root, omit workspace and pass workdir instead)."},
				"workdir":           map[string]any{"type": "string", "description": "Relative working directory or nested repository inside the workspace."},
				"yield_time_ms":     map[string]any{"type": "integer", "minimum": 0, "maximum": 30000},
				"max_output_tokens": map[string]any{"type": "integer", "minimum": 0},
				"shell":             map[string]any{"type": "string"},
				"raw":               map[string]any{"type": "boolean"},
			},
			"required":             []string{"cmd"},
			"additionalProperties": false,
		},
		Handler: handleExecCommand(deps),
	}
}

func handleExecCommand(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			Cmd             string `json:"cmd"`
			Workspace       string `json:"workspace"`
			Workdir         string `json:"workdir"`
			YieldTimeMs     int    `json:"yield_time_ms"`
			MaxOutputTokens int    `json:"max_output_tokens"`
			Shell           string `json:"shell"`
			Raw             bool   `json:"raw"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if strings.TrimSpace(args.Cmd) == "" {
			return ToolOutcome{IsError: true, Text: "cmd is required"}
		}

		cfg := getConfig(deps)
		if !cfg.AllowShell {
			return ToolOutcome{IsError: true, Text: "shell execution not allowed by configuration (allowShell is false)"}
		}
		if deps == nil || deps.Workspace == nil {
			return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
		}
		if deps.Exec == nil {
			return ToolOutcome{IsError: true, Text: "exec manager not initialized"}
		}

		chatID := chatctx.FromContext(ctx)
		rootPath, workdir, err := resolveExecWorkdir(deps.Workspace, chatID, args.Workspace, args.Workdir)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}

		if deps.Checkpoints != nil {
			cpRoot := rootPath
			if subRepo, ok := findEnclosingGitRepo(workdir, rootPath); ok {
				cpRoot = subRepo
			}
			if err := deps.Checkpoints.RecordPreMutation(ctx, cpRoot); err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
		}

		res, err := deps.Exec.ExecCommand(ctx, execmgr.ExecRequest{
			Cmd:             args.Cmd,
			Workdir:         workdir,
			YieldTimeMS:     args.YieldTimeMs,
			MaxOutputTokens: args.MaxOutputTokens,
			Shell:           args.Shell,
			Raw:             args.Raw,
			OwnerChatID:     chatID,
			Env:             deps.Workspace.EnvForPath(rootPath),
		})
		if err != nil {
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("command execution failed: %v", err)}
		}

		return ToolOutcome{
			Text:       formatExecResult(res, chatID, cfg.WatchdogReminder),
			Structured: res,
			LiveMeta:   ExecLiveMeta{Workdir: workdir, Result: res},
		}
	}
}

func writeStdinTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "write_stdin",
		Title:            "Write to Interactive Session",
		Description:      "Polls (empty chars), writes stdin, or interrupts (lone \\u0003 / force_kill=true) an active exec_command session_id.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    false,
		RequiresShell:    true,
		MutatesWorkspace: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id":        map[string]any{"type": "integer", "minimum": 1},
				"chars":             map[string]any{"type": "string"},
				"yield_time_ms":     map[string]any{"type": "integer", "minimum": 0, "maximum": 30000},
				"max_output_tokens": map[string]any{"type": "integer", "minimum": 0},
				"force_kill":        map[string]any{"type": "boolean"},
			},
			"required":             []string{"session_id"},
			"additionalProperties": false,
		},
		Handler: handleWriteStdin(deps),
	}
}

func handleWriteStdin(deps *Deps) func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	return func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
		args, err := DecodeArgs[struct {
			SessionID       int    `json:"session_id"`
			Chars           string `json:"chars"`
			YieldTimeMs     int    `json:"yield_time_ms"`
			MaxOutputTokens int    `json:"max_output_tokens"`
			ForceKill       bool   `json:"force_kill"`
		}](rawArgs)
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
		if args.SessionID < 1 {
			return ToolOutcome{IsError: true, Text: "session_id must be >= 1"}
		}

		cfg := getConfig(deps)
		if !cfg.AllowShell {
			return ToolOutcome{IsError: true, Text: "shell execution not allowed by configuration (allowShell is false)"}
		}
		if deps == nil || deps.Exec == nil {
			return ToolOutcome{IsError: true, Text: "exec manager not initialized"}
		}

		chatID := chatctx.FromContext(ctx)
		res, err := deps.Exec.WriteStdin(ctx, execmgr.WriteStdinRequest{
			SessionID:       args.SessionID,
			Chars:           args.Chars,
			YieldTimeMS:     args.YieldTimeMs,
			MaxOutputTokens: args.MaxOutputTokens,
			ForceKill:       args.ForceKill,
			OwnerChatID:     chatID,
		})
		if err != nil {
			if errors.Is(err, execmgr.ErrSessionNotFound) {
				active := deps.Exec.ActiveSessionsFor(chatID)
				if len(active) == 0 {
					return ToolOutcome{
						IsError: true,
						Text:    fmt.Sprintf("exec session %d not found (no active sessions)", args.SessionID),
					}
				}
				ids := make([]string, 0, len(active))
				for _, s := range active {
					ids = append(ids, strconv.Itoa(s.SessionID))
				}
				return ToolOutcome{
					IsError: true,
					Text:    fmt.Sprintf("exec session %d not found; active session_ids: %s", args.SessionID, strings.Join(ids, ", ")),
				}
			}
			return ToolOutcome{IsError: true, Text: fmt.Sprintf("write_stdin failed: %v", err)}
		}

		return ToolOutcome{
			Text:       formatExecResult(res, chatID, cfg.WatchdogReminder),
			Structured: res,
			LiveMeta:   ExecLiveMeta{Result: res},
		}
	}
}

// HasInput reports whether a call of write_stdin sends text to its command. Other calls only
// read or stop it.
func HasInput(rawArgs json.RawMessage) bool {
	var args struct {
		Chars     string `json:"chars"`
		ForceKill bool   `json:"force_kill"`
	}
	_ = json.Unmarshal(rawArgs, &args)
	return args.Chars != "" && args.Chars != "\u0003" && !args.ForceKill
}

func resolveExecWorkdir(ws *workspace.Manager, chatID, workspaceRef, requested string) (root, workdir string, err error) {
	const attachFirst = "attach a workspace before running exec_command"
	if strings.TrimSpace(workspaceRef) == "" {
		root = ws.ActiveRootFor(chatID)
	} else {
		root, err = ws.RootForWorkspaceHintFor(chatID, workspaceRef, "workdir")
		if err != nil {
			return "", "", err
		}
	}
	if requested == "" {
		if root == "" {
			return "", "", errors.New("no active workspace; " + attachFirst)
		}
		return root, root, nil
	}

	resolved, err := ws.ResolvePathInWorkspaceFor(chatID, workspaceRef, requested)
	if err != nil {
		if root == "" {
			err = fmt.Errorf("%w; %s", err, attachFirst)
		}
		return "", "", err
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return "", "", fmt.Errorf("workdir %q: %w", requested, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("workdir %q is not a directory", requested)
	}
	return resolved.Root, resolved.AbsPath, nil
}

func formatExecResult(res execmgr.ExecResult, chatID string, watchdogReminder bool) string {
	var parts []string
	if res.Exited {
		exitCode := 0
		if res.ExitCode != nil {
			exitCode = *res.ExitCode
		}
		parts = append(parts, fmt.Sprintf("exit_code=%d", exitCode))
	} else {
		parts = append(parts, fmt.Sprintf("running session_id=%d", res.SessionID))
	}
	parts = append(parts, fmt.Sprintf("duration_ms=%d", res.DurationMS))
	if res.ArtifactURI != "" {
		parts = append(parts, fmt.Sprintf("raw=%s", res.ArtifactURI))
	}
	if res.Minimized {
		parts = append(parts, "minimized=true")
	}

	var sb strings.Builder
	sb.WriteString("[" + strings.Join(parts, " | ") + "]")
	if !res.Exited {
		sb.WriteString(fmt.Sprintf("\nProcess still running. Poll or send input with write_stdin(session_id=%d); send \"\\u0003\" to interrupt.", res.SessionID))
		if watchdogReminder {
			chatHint := "your chat_id"
			if chatctx.IsExplicitID(chatID) {
				chatHint = fmt.Sprintf("chat_id=%s", chatID)
			}
			sb.WriteString(fmt.Sprintf("\n[Watchdog reminder: If a scheduler tool is available and no one-shot watchdog is active, call clock_curr_time and set a one-shot watchdog for NOW + 10m (never recurring) with %s and session_id=%d.]", chatHint, res.SessionID))
		}
	}
	if res.Output != "" {
		sb.WriteString("\n")
		sb.WriteString(res.Output)
	}
	if res.ArtifactURI != "" && !strings.Contains(res.Output, res.ArtifactURI) {
		sb.WriteString(fmt.Sprintf("\n[raw: %s]", res.ArtifactURI))
	}
	return sb.String()
}
