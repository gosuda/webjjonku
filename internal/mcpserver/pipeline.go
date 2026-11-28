package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/audit"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
)

// ToolLiveEvent carries rich, secret-redacted real-time tool execution details
// (including Myers file diffs and inline LSP diagnostics) for terminal streaming.
type ToolLiveEvent struct {
	Time        time.Time
	CallID      string
	Tool        string
	Status      string
	DurationMs  int64
	Workspace   string
	TargetPath  string
	TargetExtra string
	Command     string
	Pattern     string
	Action      string
	Count       int
	Error       string
	Diagnostics []string
	Diffs       []hashline.FileDiff
}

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
		var panicStack []failure.Frame

		func() {
			defer func() {
				if p := recover(); p != nil {
					panicVal = p
					panicStack = failure.CaptureStack(1)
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
				IsError:         true,
				InternalFailure: true,
				Text:            fmt.Sprintf("Internal error: tool execution panicked: %v", panicVal),
			}
			r.RecordFailure(failure.Input{
				Class:     failure.ClassPanic,
				Component: "mcpserver",
				Tool:      def.Name,
				CallID:    callID,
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
				Error:     outcome.Text,
				Args:      rawArgs,
			})
		}

		// Refresh activeRoot in case set_project_root changed the active workspace.
		activeRoot = r.ActiveRoot()
		text := outcome.Text

		// Step 6: Inline LSP diagnostics on modified files (computed here, appended
		// AFTER Step 7/8 spill and budget truncation so diagnostics are never dropped).
		var diagLines []string
		if !outcome.IsError && len(outcome.ModifiedFiles) > 0 && r.lspPool != nil {
			for _, mf := range outcome.ModifiedFiles {
				wsRoot := activeRoot
				if r.workspace != nil && mf.AbsPath != "" {
					if resolved, rErr := r.workspace.ResolvePath(mf.AbsPath); rErr == nil && resolved.Root != "" {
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
				if ref, spillErr := store.Spill("tool-"+callID, []byte(text)); spillErr == nil {
					preview, _ := budget.WindowLines(text, artifact.InlineMaxLines, artifact.InlineMaxBytes)
					text = fmt.Sprintf("%s\n\n[raw: %s]", preview, ref.URI)
				}
			}
		}

		// Step 8: 3-Layer UTF-8 Budget, protected inline LSP diagnostics, LoopGuard warning, and Plan Reminder footer.
		if !outcome.SkipBudget && !handlesOwnBudget(def.Name) {
			text, _ = budget.TruncateLines(text, budget.DefaultMaxLineBytes)
			text, _ = budget.TruncateTokens(text, defaultToolMaxTokens)
		}

		if len(diagLines) > 0 {
			text += "\n\n<lsp_diagnostics>\n" + strings.Join(diagLines, "\n") + "\n</lsp_diagnostics>"
		}

		var parsedArgs map[string]any
		_ = json.Unmarshal(rawArgs, &parsedArgs)
		if parsedArgs == nil {
			parsedArgs = map[string]any{}
		}

		didMutate := isMutatingCall(def, parsedArgs)
		mutatedOK := didMutate && isSuccessfulMutation(def.Name, outcome)

		if r.guard != nil {
			if warn, _ := r.guard.RecordCall(def.Name, parsedArgs, text, didMutate, mutatedOK); warn != "" {
				text += "\n\n" + warn
			}
		}

		if !outcome.IsError && r.guard != nil && didMutate {
			hasIncomplete := false
			if r.memoryStore != nil && activeRoot != "" {
				hasIncomplete = r.memoryStore.HasIncompletePlan(activeRoot)
			}
			if reminder := r.guard.RecordMutation(def.Name, hasIncomplete); reminder != "" {
				text += "\n\n" + reminder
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
			if auditErr := r.auditLogger.LastError(); auditErr != nil {
				r.recordAuditErrorOnce(auditErr)
			}
		}
		r.emitSSE("audit", ev)

		liveEv := buildToolLiveEvent(r, nowUTC, callID, def.Name, status, durationMs, activeRoot, parsedArgs, outcome, diagLines, errField, cfg.ShieldSecrets)
		r.emitSSE("tool_live", liveEv)

		return &mcp.CallToolResult{
			Content:           contentList,
			IsError:           outcome.IsError,
			StructuredContent: outcome.Structured,
		}, nil
	}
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
		switch res := outcome.Structured.(type) {
		case execmgr.ExecResult:
			if res.Exited && res.ExitCode != nil && *res.ExitCode != 0 {
				return false
			}
		case *execmgr.ExecResult:
			if res != nil && res.Exited && res.ExitCode != nil && *res.ExitCode != 0 {
				return false
			}
		}
		return true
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

func buildToolLiveEvent(
	r *Runtime,
	ts time.Time,
	callID, toolName, status string,
	durationMs int64,
	activeRoot string,
	parsedArgs map[string]any,
	outcome tools.ToolOutcome,
	diagLines []string,
	errField string,
	shieldSecrets bool,
) ToolLiveEvent {
	mask := func(s string) string {
		if !shieldSecrets || s == "" {
			return s
		}
		if r != nil && r.vault != nil {
			m, _ := r.vault.MaskString(s)
			return m
		}
		m, _ := secretshield.MaskString(s)
		return m
	}

	ev := ToolLiveEvent{
		Time:       ts,
		CallID:     callID,
		Tool:       toolName,
		Status:     status,
		DurationMs: durationMs,
		Workspace:  activeRoot,
		Error:      mask(firstLineCompact(errField, 140)),
	}

	if wsArg, ok := parsedArgs["workspace"].(string); ok && strings.TrimSpace(wsArg) != "" && r.workspace != nil {
		if resolved, err := r.workspace.ResolvePath(strings.TrimSpace(wsArg)); err == nil && resolved.Root != "" {
			ev.Workspace = resolved.Root
		}
	}

	resolveArgPath := func(raw string) (absPath, extra string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return "", ""
		}
		if strings.HasPrefix(raw, "artifact://") {
			return "", raw
		}
		base, sel := splitReadSelector(raw)
		if r.workspace != nil {
			if resolved, err := r.workspace.ResolvePath(base); err == nil && resolved.AbsPath != "" {
				return resolved.AbsPath, sel
			}
		}
		if filepath.IsAbs(base) {
			return filepath.Clean(base), sel
		}
		if ev.Workspace != "" {
			return filepath.Clean(filepath.Join(ev.Workspace, base)), sel
		}
		return "", raw
	}

	switch toolName {
	case "read_file":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
	case "write_file", "view_image":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
	case "edit":
		if len(outcome.Diffs) > 0 {
			ev.TargetPath = outcome.Diffs[0].AbsPath
			if outcome.Diffs[0].MoveAbsPath != "" {
				ev.TargetPath = outcome.Diffs[0].MoveAbsPath
			}
			if len(outcome.Diffs) > 1 {
				ev.Count = len(outcome.Diffs)
			}
		}
	case "batch_read":
		if reqs, ok := parsedArgs["requests"].([]any); ok {
			ev.Count = len(reqs)
		}
	case "list_directory", "tree":
		if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		} else {
			ev.TargetPath = ev.Workspace
		}
	case "grep", "glob":
		if pat, ok := parsedArgs["pattern"].(string); ok {
			ev.Pattern = mask(truncateRunes(strings.TrimSpace(pat), 80))
		}
		if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		} else {
			ev.TargetPath = ev.Workspace
		}
	case "lsp":
		if act, ok := parsedArgs["action"].(string); ok {
			ev.Action = strings.TrimSpace(act)
		}
		if p, ok := parsedArgs["path"].(string); ok && strings.TrimSpace(p) != "" {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
	case "exec_command":
		if cmd, ok := parsedArgs["cmd"].(string); ok {
			ev.Command = mask(firstLineCompact(cmd, 100))
		}
		ev.TargetPath = ev.Workspace
	case "write_stdin":
		if sid, ok := parsedArgs["session_id"].(string); ok {
			ev.TargetExtra = strings.TrimSpace(sid)
		}
	case "git_status", "git_log", "show_diff", "git_commit", "git_push":
		ev.TargetPath = ev.Workspace
		if msg, ok := parsedArgs["message"].(string); ok && strings.TrimSpace(msg) != "" {
			ev.TargetExtra = mask(firstLineCompact(msg, 72))
		}
	case "set_project_root":
		if p, ok := parsedArgs["path"].(string); ok {
			ev.TargetPath, ev.TargetExtra = resolveArgPath(p)
		}
	case "skills_read":
		if name, ok := parsedArgs["name"].(string); ok {
			ev.TargetExtra = strings.TrimSpace(name)
		}
	}

	if len(diagLines) > 0 {
		ev.Diagnostics = make([]string, len(diagLines))
		for i, line := range diagLines {
			ev.Diagnostics[i] = mask(line)
		}
	}

	if len(outcome.Diffs) > 0 {
		ev.Diffs = make([]hashline.FileDiff, len(outcome.Diffs))
		for i, d := range outcome.Diffs {
			cp := d
			if len(d.Hunks) > 0 {
				cp.Hunks = make([]hashline.DiffHunk, len(d.Hunks))
				for hi, h := range d.Hunks {
					hc := h
					hc.Context = mask(h.Context)
					if len(h.Lines) > 0 {
						hc.Lines = make([]hashline.DiffLine, len(h.Lines))
						for li, ln := range h.Lines {
							lc := ln
							lc.Text = mask(ln.Text)
							hc.Lines[li] = lc
						}
					}
					cp.Hunks[hi] = hc
				}
			}
			ev.Diffs[i] = cp
		}
	}

	return ev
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
