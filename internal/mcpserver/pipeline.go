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
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
)

const (
	defaultToolMaxTokens = 8000
	maxAuditSummaryRunes = 160
)

var callIDCounter atomic.Uint64

func generateCallID() string {
	id := callIDCounter.Add(1)
	return fmt.Sprintf("call-%d", id)
}

// BuildMiddlewareHandler wraps a native tool definition in the full 10-step
// middleware pipeline using live runtime configuration on every call.
func BuildMiddlewareHandler(r *Runtime, def tools.ToolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Step 1: Unique call_id, chat_id extraction/minting, timer, and panic recovery.
		callID := generateCallID()
		start := r.now()
		cfg := r.Config()

		var rawArgs json.RawMessage
		if req != nil && req.Params != nil && len(bytes.TrimSpace(req.Params.Arguments)) > 0 {
			rawArgs = req.Params.Arguments
		} else {
			rawArgs = json.RawMessage(`{}`)
		}

		chatID, explicitChatID, handlerArgs, chatIDErr := extractChatID(rawArgs)
		if chatIDErr == nil {
			if def.Name == "get_agent_brief" && !explicitChatID {
				chatID = chatctx.NewID()
				explicitChatID = true
				ctx = chatctx.WithMinted(chatctx.WithID(ctx, chatID), true)
			} else {
				ctx = chatctx.WithID(ctx, chatID)
			}
			if explicitChatID && r.sessions != nil {
				r.sessions.TouchAndHydrate(chatID, r.workspace)
			}
		} else {
			ctx = chatctx.WithID(ctx, chatctx.DefaultID)
		}
		loggedChatID := ""
		if chatctx.IsExplicitID(chatID) {
			loggedChatID = chatID
		}

		activeRoot := r.ActiveRootFor(chatID)

		var outcome tools.ToolOutcome
		var panicVal any
		var panicStack []failure.Frame

		if chatIDErr != nil {
			outcome = tools.ToolOutcome{
				IsError: true,
				Text:    fmt.Sprintf("Error: %v", chatIDErr),
			}
		} else {
			func() {
				defer func() {
					if p := recover(); p != nil {
						panicVal = p
						panicStack = failure.CaptureStack(1)
						r.logger.Error().
							Str("tool", def.Name).
							Interface("panic", p).
							Str("call_id", callID).
							Str("chat_id", loggedChatID).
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
				outcome = def.Handler(ctx, handlerArgs)
			}()
		}

		if panicVal != nil {
			outcome = tools.ToolOutcome{
				IsError:         true,
				InternalFailure: true,
				Text:            fmt.Sprintf("Internal error: tool execution panicked: %v", panicVal),
			}
			r.RecordFailure(failure.Input{
				Class:     failure.ClassPanic,
				Component: "mcpserver",
				Tool:      def.Name,
				CallID:    callID,
				ChatID:    loggedChatID,
				Error:     fmt.Sprintf("recovered panic: %v", panicVal),
				Args:      rawArgs,
				Stack:     panicStack,
			})
		} else if outcome.InternalFailure {
			r.RecordFailure(failure.Input{
				Class:     failure.ClassToolInternal,
				Component: "tools",
				Tool:      def.Name,
				CallID:    callID,
				ChatID:    loggedChatID,
				Error:     outcome.Text,
				Args:      rawArgs,
			})
		}

		// Refresh activeRoot in case set_project_root changed this chat's active workspace.
		activeRoot = r.ActiveRootFor(chatID)
		text := outcome.Text

		// Step 6: Inline LSP diagnostics on modified files (computed here, appended
		// AFTER Step 7/8 spill and budget truncation so diagnostics are never dropped).
		var diagLines []string
		if !outcome.IsError && len(outcome.ModifiedFiles) > 0 && r.lspPool != nil {
			for _, mf := range outcome.ModifiedFiles {
				wsRoot := activeRoot
				if r.workspace != nil && mf.AbsPath != "" {
					if resolved, rErr := r.workspace.ResolvePathFor(chatID, mf.AbsPath); rErr == nil && resolved.Root != "" {
						wsRoot = resolved.Root
					}
				}
				if wsRoot == "" {
					continue
				}
				lspRoot := lsp.ResolveProjectRoot(mf.AbsPath, wsRoot)
				diags, err := r.lspPool.PostEditDiagnostics(ctx, lspRoot, mf.AbsPath, mf.Content)
				if err != nil || len(diags) == 0 {
					continue
				}
				for _, d := range diags {
					rel := mf.RelPath
					if rel == "" {
						rel = d.RelPath
					}
					diagLines = append(diagLines, lsp.FormatDiagnostic(d, rel))
				}
			}
		}

		// Step 7: Raw Artifact Spill before truncation for tools without self-managed spill.
		if !outcome.IsError && !outcome.SkipBudget && !handlesOwnSpill(def.Name) {
			store := r.Artifacts()
			if store != nil && !strings.Contains(text, "artifact://") &&
				(len(text) > artifact.InlineMaxBytes || countLines(text) > artifact.InlineMaxLines) {
				spillSession := "tool-" + callID
				if chatctx.IsExplicitID(chatID) {
					spillSession = chatctx.StorageKey(chatID)
				}
				if ref, spillErr := store.Spill(spillSession, []byte(text)); spillErr == nil {
					preview, _ := budget.WindowLines(text, artifact.InlineMaxLines, artifact.InlineMaxBytes)
					text = fmt.Sprintf("%s\n\n[raw: %s]", preview, ref.URI)
				}
			}
		}

		// Step 8: 3-Layer UTF-8 Budget, protected inline LSP diagnostics, LoopGuard warning, Plan Reminder, and chat_id echo.
		if !outcome.SkipBudget && !handlesOwnBudget(def.Name) {
			text, _ = budget.TruncateLines(text, budget.DefaultMaxLineBytes)
			text, _ = budget.TruncateTokens(text, defaultToolMaxTokens)
		}

		if len(diagLines) > 0 {
			text += "\n\n<lsp_diagnostics>\n" + strings.Join(diagLines, "\n") + "\n</lsp_diagnostics>"
		}

		var parsedArgs map[string]any
		_ = json.Unmarshal(handlerArgs, &parsedArgs)
		if parsedArgs == nil {
			parsedArgs = map[string]any{}
		}

		didMutate := isMutatingCall(def, parsedArgs)
		mutatedOK := didMutate && isSuccessfulMutation(def.Name, outcome)

		guard := r.GuardFor(ctx)
		if guard != nil {
			if warn, _ := guard.RecordCall(def.Name, parsedArgs, text, didMutate, mutatedOK); warn != "" {
				text += "\n\n" + warn
			}
		}

		if !outcome.IsError && guard != nil && didMutate {
			hasIncomplete := false
			if r.memoryStore != nil && activeRoot != "" {
				hasIncomplete = r.memoryStore.HasIncompletePlanForChat(activeRoot, chatID)
			}
			if reminder := guard.RecordMutation(def.Name, hasIncomplete); reminder != "" {
				text += "\n\n" + reminder
			}
		}

		if chatIDErr == nil {
			if chatctx.IsExplicitID(chatID) {
				text += "\n\n[chat: " + chatID + "]"
			} else if def.Name != "get_agent_brief" && r.sessions != nil {
				if activeChats := r.sessions.RecentActiveExplicitCount(); activeChats >= 2 {
					text += fmt.Sprintf(
						"\n\n[WARN: chat_id omitted while %d chats are active; pass chat_id=\"...\" from your latest [chat: ...] tag or %s]",
						activeChats,
						chatctx.SandboxIDFile,
					)
				}
			}
		}

		// Step 9: Live reversible Secret Shield masking and complete TextContent serialization.
		if cfg.ShieldSecrets {
			if r.vault != nil {
				text, _ = r.vault.MaskString(text)
			} else {
				text, _ = secretshield.MaskString(text)
			}
			if outcome.Structured != nil {
				outcome.Structured = maskStructuredContent(r.vault, outcome.Structured)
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

		nowUTC := r.now().UTC()
		ev := audit.Event{
			Timestamp:  nowUTC,
			CallID:     callID,
			ChatID:     loggedChatID,
			Category:   "tool",
			Tool:       def.Name,
			Action:     "call",
			Status:     status,
			Workspace:  activeRoot,
			Summary:    summarizeOutcome(def.Name, text),
			Error:      errField,
			DurationMs: durationMs,
		}
		live := liveEventBuilder{
			runtime:       r,
			shieldSecrets: cfg.ShieldSecrets,
			args:          parsedArgs,
			outcome:       &outcome,
		}
		live.emitAuditAndLive(ev, diagLines)

		return &mcp.CallToolResult{
			Content:           contentList,
			IsError:           outcome.IsError,
			StructuredContent: outcome.Structured,
		}, nil
	}
}

func (ev *liveEventBuilder) emitAuditAndLive(event audit.Event, diagLines []string) {
	if ev.runtime.auditLogger != nil {
		ev.runtime.auditLogger.Record(event)
		if auditErr := ev.runtime.auditLogger.LastError(); auditErr != nil {
			ev.runtime.recordAuditErrorOnce(auditErr)
		}
	}
	ev.runtime.emitSSE("audit", event)

	ev.Time = event.Timestamp
	ev.CallID = event.CallID
	ev.ChatID = event.ChatID
	ev.Tool = event.Tool
	ev.Status = event.Status
	ev.DurationMs = event.DurationMs
	ev.Workspace = event.Workspace
	ev.runtime.emitSSE("tool_live", ev.render(event.Error, diagLines))
}

func extractChatID(rawArgs json.RawMessage) (chatID string, explicit bool, stripped json.RawMessage, err error) {
	if !bytes.Contains(rawArgs, []byte(chatctx.ParamName)) {
		return chatctx.DefaultID, false, rawArgs, nil
	}
	var obj map[string]json.RawMessage
	if uErr := json.Unmarshal(rawArgs, &obj); uErr != nil || obj == nil {
		return chatctx.DefaultID, false, rawArgs, nil
	}
	rawVal, present := obj[chatctx.ParamName]
	if !present {
		return chatctx.DefaultID, false, rawArgs, nil
	}
	delete(obj, chatctx.ParamName)

	trimmedVal := bytes.TrimSpace(rawVal)
	var strVal string
	if len(trimmedVal) > 0 && !bytes.Equal(trimmedVal, []byte("null")) {
		if sErr := json.Unmarshal(trimmedVal, &strVal); sErr != nil {
			return "", false, rawArgs, fmt.Errorf("invalid %s: expected string", chatctx.ParamName)
		}
	}
	norm, nErr := chatctx.Normalize(strVal)
	if nErr != nil {
		return "", false, rawArgs, nErr
	}
	reEncoded, mErr := json.Marshal(obj)
	if mErr != nil {
		return "", false, rawArgs, fmt.Errorf("re-encode arguments: %w", mErr)
	}
	return norm, chatctx.IsExplicitID(norm), json.RawMessage(reEncoded), nil
}

func maskStructuredContent(vault *secretshield.Vault, v any) any {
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
	if vault != nil {
		masked, _ := vault.MaskJSONValue(normalized)
		return masked
	}
	masked, _ := secretshield.MaskJSONValue(normalized)
	return masked
}

func isSuccessfulMutation(toolName string, outcome tools.ToolOutcome) bool {
	if outcome.IsError {
		return false
	}
	switch toolName {
	case "edit":
		// Aborted or no-op edit calls did not mutate workspace state.
		return len(outcome.ModifiedFiles) > 0 || len(outcome.Diffs) > 0
	case "exec_command", "write_stdin":
		var res *execmgr.ExecResult
		switch value := outcome.Structured.(type) {
		case execmgr.ExecResult:
			res = &value
		case *execmgr.ExecResult:
			res = value
		}
		return res == nil || !res.Exited || res.ExitCode == nil || *res.ExitCode == 0
	default:
		return true
	}
}

func handlesOwnSpill(toolName string) bool {
	switch toolName {
	case "exec_command", "write_stdin", "show_diff", "get_agent_brief", "get_project_doc", "read_file", "batch_read", "session_handoff":
		return true
	default:
		return false
	}
}

func handlesOwnBudget(toolName string) bool {
	switch toolName {
	case "get_agent_brief", "get_project_doc", "read_file", "batch_read":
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

func splitReadSelector(raw string) (base, selector string) {
	// Skip Windows drive letter colon (e.g. C:\foo\bar.go:10-20).
	searchStart := 0
	if len(raw) >= 2 && raw[1] == ':' && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) {
		searchStart = 2
	}
	idx := strings.IndexByte(raw[searchStart:], ':')
	if idx < 0 {
		return raw, ""
	}
	splitAt := searchStart + idx
	return raw[:splitAt], raw[splitAt:]
}

func firstLineCompact(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	return truncateRunes(trimmed, maxRunes)
}
