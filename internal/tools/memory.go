package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/memory"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/snapcompact"
)

type memKVArgs = struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type memKeyArgs = struct {
	Key string `json:"key"`
}

type planStepArg = struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

type planArgs = struct {
	Explanation string        `json:"explanation"`
	Plan        []planStepArg `json:"plan"`
}

type handoffArgs = struct {
	Goal           string `json:"goal"`
	Constraints    string `json:"constraints"`
	KeyDecisions   string `json:"key_decisions"`
	NextSteps      string `json:"next_steps"`
	SaveSnapFrames bool   `json:"save_snap_frames"`
}

// RegisterMemoryTools registers Category F tools (22-27):
// recall, remember, update_memory_note, forget_memory_note, update_plan, session_handoff.
func RegisterMemoryTools(deps *Deps) []ToolDef {
	return []ToolDef{
		recallTool(deps),
		rememberTool(deps),
		updateNoteTool(deps),
		forgetNoteTool(deps),
		updatePlanTool(deps),
		handoffTool(deps),
	}
}

func memoryCheck(deps *Deps) string {
	if deps == nil || deps.Workspace == nil {
		return "workspace manager not initialized"
	}
	if deps.Memory == nil {
		return "memory store not initialized"
	}
	return ""
}

func recallTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "recall",
		Title:       "Recall Memory & Plan",
		Description: "Reads active project memory notes and plan from project-external persistent storage.",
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
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			chatID := chatctx.FromContext(ctx)
			root := deps.Workspace.ActiveRootFor(chatID)
			summary, _, err := deps.Memory.RecallForChat(root, chatID)
			if err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("recall failed: %v", err)}
			}
			return ToolOutcome{Text: summary}
		},
	}
}

func rememberTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "remember",
		Title:            "Remember Note",
		Description:      "Creates a new persistent memory note (rejects duplicate keys; enforces 16 KiB total notes budget).",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    true,
		MutatesWorkspace: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key":   map[string]any{"type": "string", "minLength": 1},
				"value": map[string]any{"type": "string", "minLength": 1},
			},
			"required":             []string{"key", "value"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			args, err := DecodeArgs[memKVArgs](rawArgs)
			if err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			cfg := getConfig(deps)
			if !cfg.AllowWrite {
				return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
			}
			root := deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
			if err := deps.Memory.Remember(root, args.Key, args.Value); err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("remember failed: %v", err)}
			}
			return ToolOutcome{Text: fmt.Sprintf("Remembered note `%s`.", args.Key)}
		},
	}
}

func updateNoteTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "update_memory_note",
		Title:            "Update Memory Note",
		Description:      "Replaces an existing persistent memory note (errors if key is absent; enforces 16 KiB budget).",
		ReadOnly:         false,
		Idempotent:       true,
		RequiresWrite:    true,
		MutatesWorkspace: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key":   map[string]any{"type": "string", "minLength": 1},
				"value": map[string]any{"type": "string", "minLength": 1},
			},
			"required":             []string{"key", "value"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			args, err := DecodeArgs[memKVArgs](rawArgs)
			if err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			cfg := getConfig(deps)
			if !cfg.AllowWrite {
				return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
			}
			root := deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
			if err := deps.Memory.UpdateNote(root, args.Key, args.Value); err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("update memory note failed: %v", err)}
			}
			return ToolOutcome{Text: fmt.Sprintf("Updated memory note `%s`.", args.Key)}
		},
	}
}

func forgetNoteTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "forget_memory_note",
		Title:            "Forget Memory Note",
		Description:      "Deletes an existing persistent memory note (errors if key is absent).",
		ReadOnly:         false,
		Idempotent:       true,
		RequiresWrite:    true,
		MutatesWorkspace: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"key": map[string]any{"type": "string", "minLength": 1},
			},
			"required":             []string{"key"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			args, err := DecodeArgs[memKeyArgs](rawArgs)
			if err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			cfg := getConfig(deps)
			if !cfg.AllowWrite {
				return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
			}
			root := deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
			if err := deps.Memory.ForgetNote(root, args.Key); err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("forget memory note failed: %v", err)}
			}
			return ToolOutcome{Text: fmt.Sprintf("Deleted memory note `%s`.", args.Key)}
		},
	}
}

func convertPlan(in []planStepArg) ([]memory.PlanStep, int, bool) {
	steps := make([]memory.PlanStep, 0, len(in))
	inProgress := 0
	hasIncomplete := false
	for _, s := range in {
		if s.Status == memory.StatusInProgress {
			inProgress++
		}
		if s.Status != memory.StatusCompleted {
			hasIncomplete = true
		}
		steps = append(steps, memory.PlanStep{Step: s.Step, Status: s.Status})
	}
	return steps, inProgress, hasIncomplete
}

func watchdogText(chatID string) string {
	chatHint := "your chat_id"
	if chatctx.IsExplicitID(chatID) {
		chatHint = fmt.Sprintf("chat_id=%s", chatID)
	}
	return fmt.Sprintf("\n[Watchdog reminder: If a scheduler tool is available and no one-shot watchdog is active for this task, call clock_curr_time and set a one-shot watchdog for NOW + 10m (never recurring) with %s.]", chatHint)
}

func updatePlanTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "update_plan",
		Title:            "Update Plan",
		Description:      "Updates current execution plan checklist (at most one in_progress step) and resets the plan-reminder counter. When starting a multi-step task with a scheduler tool available, set a one-shot watchdog (clock_curr_time + 10m) right away.",
		ReadOnly:         false,
		Idempotent:       true,
		RequiresWrite:    true,
		MutatesWorkspace: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"explanation": map[string]any{"type": "string"},
				"plan": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"step":   map[string]any{"type": "string", "minLength": 1},
							"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
						},
						"required":             []string{"step", "status"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"plan"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			args, err := DecodeArgs[planArgs](rawArgs)
			if err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			cfg := getConfig(deps)
			if !cfg.AllowWrite {
				return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
			}
			chatID := chatctx.FromContext(ctx)
			root := deps.Workspace.ActiveRootFor(chatID)
			steps, inProgress, hasIncomplete := convertPlan(args.Plan)
			if inProgress > 1 {
				return ToolOutcome{IsError: true, Text: "at most one step can be in_progress at a time"}
			}
			checklist, err := deps.Memory.UpdatePlanForChat(root, chatID, args.Explanation, steps)
			if err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("update plan failed: %v", err)}
			}
			if g := guardFor(deps, ctx); g != nil {
				g.ResetPlanCounter()
			}
			if cfg.WatchdogReminder && hasIncomplete {
				checklist += watchdogText(chatID)
			}
			return ToolOutcome{Text: checklist}
		},
	}
}

func handoffFailed(deps *Deps, chatID string) []memory.FailedCommandRecord {
	if deps.Exec == nil {
		return nil
	}
	var out []memory.FailedCommandRecord
	for _, fc := range deps.Exec.RecentFailedCommandsFor(chatID, 10) {
		out = append(out, memory.FailedCommandRecord{
			Command:     fc.Cmd,
			ExitCode:    fc.ExitCode,
			Summary:     fc.Summary,
			ArtifactURI: fc.ArtifactURI,
		})
	}
	return out
}

func handoffArtifacts(deps *Deps, chatID string) []artifact.ArtifactMeta {
	if deps.Artifacts == nil {
		return nil
	}
	store := deps.Artifacts()
	if store == nil {
		return nil
	}
	if chatctx.IsExplicitID(chatID) {
		return store.ListForSession(chatctx.StorageKey(chatID))
	}
	return store.List()
}

func handoffSnapText(deps *Deps, cfg *config.Config, workdir string, res memory.HandoffResult) string {
	if deps.SnapCompact == nil {
		return "\n\nSnapCompact frames skipped: snapcompact engine is not initialized."
	}
	packText := res.Markdown
	if cfg.ShieldSecrets {
		if deps.Vault != nil {
			packText, _ = deps.Vault.MaskString(packText)
		} else {
			packText, _ = secretshield.MaskString(packText)
		}
	}
	packOpts := snapcompact.OptionsFromConfig(cfg.SnapCompact)
	packOpts.Force = true
	packRes, packErr := deps.SnapCompact.Pack(packText, packOpts)
	if packErr != nil {
		return fmt.Sprintf("\n\nSnapCompact frames skipped: %v", packErr)
	}
	if packRes.Skipped || len(packRes.Frames) == 0 {
		return fmt.Sprintf("\n\nSnapCompact frames skipped: %s", packRes.SkipReason)
	}
	now := time.Now().UTC()
	if deps.Now != nil {
		now = deps.Now().UTC()
	}
	suffix, _ := randomHex(4)
	prefix := fmt.Sprintf("handoff-%s-%s", now.Format("20060102-150405"), suffix)
	snapDir := resolveSnapDir(deps, workdir)
	savedNames, saveErr := saveSnapFramesAtomic(snapDir, prefix, packRes.Frames)
	if saveErr != nil {
		return fmt.Sprintf("\n\nSnapCompact frames save failed: %v", saveErr)
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("\n\nSaved %d SnapCompact PNG frame(s) in `%s`:\n", len(savedNames), snapDir))
	for _, name := range savedNames {
		sb.WriteString(fmt.Sprintf("- %s\n", filepath.Join(snapDir, name)))
	}
	return sb.String()
}

func handoffTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "session_handoff",
		Title:            "Session Handoff",
		Description:      "Assembles a 6-section handoff report with tracked files, git diff stat, plan, notes, failed commands, and artifacts; saves to .webjjonku/handoffs/ and optionally writes SnapCompact PNG frames.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    true,
		MutatesWorkspace: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"goal":             map[string]any{"type": "string"},
				"constraints":      map[string]any{"type": "string"},
				"key_decisions":    map[string]any{"type": "string"},
				"next_steps":       map[string]any{"type": "string"},
				"save_snap_frames": map[string]any{"type": "boolean"},
			},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			args, err := DecodeArgs[handoffArgs](rawArgs)
			if err != nil {
				return ToolOutcome{IsError: true, Text: err.Error()}
			}
			if msg := memoryCheck(deps); msg != "" {
				return ToolOutcome{IsError: true, Text: msg}
			}
			cfg := getConfig(deps)
			if !cfg.AllowWrite {
				return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
			}
			chatID := chatctx.FromContext(ctx)
			workdir := deps.Workspace.ActiveRootFor(chatID)
			var fileOps []loopguard.FileOp
			if g := guardFor(deps, ctx); g != nil {
				fileOps = g.FileOpsSummary()
			}
			diffStat, _ := gitops.DiffStat(ctx, workdir)
			res, err := deps.Memory.BuildSessionHandoff(memory.HandoffRequest{
				WorkspaceRoot:  workdir,
				ChatID:         chatID,
				Goal:           args.Goal,
				Constraints:    args.Constraints,
				KeyDecisions:   args.KeyDecisions,
				NextSteps:      args.NextSteps,
				FileOps:        fileOps,
				GitDiffStat:    diffStat,
				FailedCommands: handoffFailed(deps, chatID),
				Artifacts:      handoffArtifacts(deps, chatID),
				Now:            deps.Now,
			})
			if err != nil {
				return ToolOutcome{IsError: true, Text: fmt.Sprintf("session handoff failed: %v", err)}
			}
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("Saved handoff report: `%s`\n\n", filepath.ToSlash(res.RelPath)))
			sb.WriteString(res.Markdown)
			sb.WriteString("\n\n")
			sb.WriteString(res.ResumePrompt)
			if args.SaveSnapFrames {
				sb.WriteString(handoffSnapText(deps, cfg, workdir, res))
			}
			return ToolOutcome{Text: sb.String()}
		},
	}
}
