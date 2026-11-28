package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/audit"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
)

const (
	defaultToolMaxTokens = 8000
	maxAuditSummaryRunes = 160
)

var callIDCounter uint64

func generateCallID() string {
	id := atomic.AddUint64(&callIDCounter, 1)
	return fmt.Sprintf("call-%d", id)
}

// BuildMiddlewareHandler wraps a native tool definition in the full 10-step
// middleware pipeline using live runtime configuration on every call.
func BuildMiddlewareHandler(r *Runtime, def tools.ToolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Step 1: Unique call_id, timer, and panic recovery.
		callID := generateCallID()
		start := r.now()
		cfg := r.Config()
		activeRoot := r.ActiveRoot()

		var rawArgs json.RawMessage
		if req != nil && req.Params != nil && len(bytes.TrimSpace(req.Params.Arguments)) > 0 {
			rawArgs = req.Params.Arguments
		} else {
			rawArgs = json.RawMessage(`{}`)
		}

		var outcome tools.ToolOutcome
		var panicVal any

		func() {
			defer func() {
				if p := recover(); p != nil {
					panicVal = p
					r.logger.Error().
						Str("tool", def.Name).
						Interface("panic", p).
						Str("call_id", callID).
						Msg("panic recovered in tool execution")
				}
			}()

			// Step 2: Live Mode Gate.
			if def.RequiresWrite && !cfg.AllowWrite {
				outcome = tools.ToolOutcome{
					IsError: true,
					Text:    "Error: write operations are disabled in read-only mode (allowWrite=false).",
				}
				return
			}
			if def.RequiresShell && !cfg.AllowShell {
				outcome = tools.ToolOutcome{
					IsError: true,
					Text:    "Error: shell execution is disabled (allowShell=false).",
				}
				return
			}
			if def.RequiresGitPush && !cfg.Git.AllowPush {
				outcome = tools.ToolOutcome{
					IsError: true,
					Text:    "Error: git push is disabled (git.allowPush=false).",
				}
				return
			}

			// Step 3/4: Pre-mutation diff checkpoint.
			if def.MutatesWorkspace && activeRoot != "" && r.checkpoints != nil {
				gitCtx := gitops.ContextWithEnv(ctx, r.workspace.EnvForPath(activeRoot))
				_ = r.checkpoints.RecordPreMutation(gitCtx, activeRoot)
			}

			// Step 5: Typed handler execution.
			outcome = def.Handler(ctx, rawArgs)
		}()

		if panicVal != nil {
			outcome = tools.ToolOutcome{
				IsError: true,
				Text:    fmt.Sprintf("Internal error: tool execution panicked: %v", panicVal),
			}
		}

		// Refresh activeRoot in case set_project_root changed the active workspace.
		activeRoot = r.ActiveRoot()
		text := outcome.Text

		// Step 6: Inline LSP diagnostics on modified files.
		if !outcome.IsError && len(outcome.ModifiedFiles) > 0 && r.lspPool != nil && activeRoot != "" {
			var diagLines []string
			for _, mf := range outcome.ModifiedFiles {
				diags, err := r.lspPool.PostEditDiagnostics(ctx, activeRoot, mf.AbsPath, mf.Content)
				if err != nil || len(diags) == 0 {
					continue
				}
				for _, d := range diags {
					rel := d.RelPath
					if rel == "" {
						rel = mf.RelPath
					}
					diagLines = append(diagLines, lsp.FormatDiagnostic(d, rel))
				}
			}
			if len(diagLines) > 0 {
				text += "\n\n<lsp_diagnostics>\n" + strings.Join(diagLines, "\n") + "\n</lsp_diagnostics>"
			}
		}

		// Step 7: Raw Artifact Spill before truncation for tools without self-managed spill.
		if !outcome.IsError && !outcome.SkipBudget && !handlesOwnSpill(def.Name) {
			store := r.Artifacts()
			if store != nil && !strings.Contains(text, "artifact://") &&
				(len(text) > artifact.InlineMaxBytes || countLines(text) > artifact.InlineMaxLines) {
				if ref, spillErr := store.Spill("tool-"+callID, []byte(text)); spillErr == nil {
					preview, _ := budget.WindowLines(text, artifact.InlineMaxLines, artifact.InlineMaxBytes)
					text = fmt.Sprintf("%s\n\n[raw: %s]", preview, ref.URI)
				}
			}
		}

		// Step 8: 3-Layer UTF-8 Budget, LoopGuard warning, and Plan Reminder footer.
		if !outcome.SkipBudget && !handlesOwnBudget(def.Name) {
			text, _ = budget.TruncateLines(text, budget.DefaultMaxLineBytes)
			text, _ = budget.TruncateTokens(text, defaultToolMaxTokens)
		}

		var parsedArgs map[string]any
		_ = json.Unmarshal(rawArgs, &parsedArgs)
		if parsedArgs == nil {
			parsedArgs = map[string]any{}
		}

		if r.guard != nil {
			if warn, _ := r.guard.CheckLoop(def.Name, parsedArgs, text); warn != "" {
				text += "\n\n" + warn
			}
		}

		if !outcome.IsError && r.guard != nil && isMutatingCall(def, parsedArgs) {
			hasIncomplete := false
			if r.memoryStore != nil && activeRoot != "" {
				hasIncomplete = r.memoryStore.HasIncompletePlan(activeRoot)
			}
			if reminder := r.guard.RecordMutation(def.Name, hasIncomplete); reminder != "" {
				text += "\n\n" + reminder
			}
		}

		// Step 9: Live RE2 Secret Shield masking and complete TextContent serialization.
		if cfg.ShieldSecrets {
			text, _ = secretshield.MaskString(text)
			if outcome.Structured != nil {
				outcome.Structured = maskStructuredContent(outcome.Structured)
			}
		}

		contentList := make([]mcp.Content, 0, 1+len(outcome.Images))
		contentList = append(contentList, &mcp.TextContent{Text: text})
		for _, img := range outcome.Images {
			if img != nil {
				contentList = append(contentList, img)
			}
		}

		// Step 10: Rotated JSONL Audit and SSE push.
		durationMs := r.now().Sub(start).Milliseconds()
		status := "ok"
		errField := ""
		if outcome.IsError {
			status = "error"
			errField = truncateRunes(text, maxAuditSummaryRunes)
		}

		ev := audit.Event{
			Timestamp:  r.now().UTC(),
			CallID:     callID,
			Category:   "tool",
			Tool:       def.Name,
			Action:     "call",
			Status:     status,
			Workspace:  activeRoot,
			Summary:    summarizeOutcome(def.Name, text),
			Error:      errField,
			DurationMs: durationMs,
		}
		if r.auditLogger != nil {
			r.auditLogger.Record(ev)
		}
		r.emitSSE("audit", ev)

		return &mcp.CallToolResult{
			Content:           contentList,
			IsError:           outcome.IsError,
			StructuredContent: outcome.Structured,
		}, nil
	}
}

func maskStructuredContent(v any) any {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		return nil
	}
	masked, _ := secretshield.MaskJSONValue(normalized)
	return masked
}

func handlesOwnSpill(toolName string) bool {
	switch toolName {
	case "exec_command", "write_stdin", "show_diff", "get_agent_brief", "get_project_doc", "read_file", "session_handoff":
		return true
	default:
		return false
	}
}

func handlesOwnBudget(toolName string) bool {
	switch toolName {
	case "get_agent_brief", "get_project_doc", "read_file":
		return true
	default:
		return false
	}
}

func isMutatingCall(def tools.ToolDef, parsedArgs map[string]any) bool {
	if def.MutatesWorkspace {
		return true
	}
	if def.Name == "lsp" {
		if applyVal, ok := parsedArgs["apply"].(bool); ok && applyVal {
			return true
		}
	}
	return false
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func summarizeOutcome(toolName, text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return toolName
	}
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return truncateRunes(trimmed, maxAuditSummaryRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}
