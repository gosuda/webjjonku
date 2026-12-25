package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/audit"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tools"
)

const (
	defaultToolMaxTokens = 8000
	maxAuditSummaryRunes = 160
)

// snapshotWait is how long one call waits for the first Git snapshot of its projects. The
// HTTP server ends a call after 120 s, and a call must not change files after that.
var snapshotWait = 45 * time.Second

var callIDCounter atomic.Uint64

func generateCallID() string {
	id := callIDCounter.Add(1)
	return fmt.Sprintf("call-%d", id)
}

type pipeCall struct {
	r            *Runtime
	def          tools.ToolDef
	ctx          context.Context
	req          *mcp.CallToolRequest
	cfg          *config.Config
	start        time.Time
	callID       string
	chatID       string
	loggedChatID string
	activeRoot   string
	rawArgs      json.RawMessage
	handlerArgs  json.RawMessage
	chatIDErr    error
	outcome      tools.ToolOutcome
	panicVal     any
	panicStack   []failure.Frame
	diagLines    []string
	text         string
	parsedArgs   map[string]any
	explicit     bool
	didMutate    bool
	mutatedOK    bool
	wait         gitops.Wait
}

func (c *pipeCall) run() (*mcp.CallToolResult, error) {
	c.setup()
	c.execute()
	c.noteFailure()
	// Refresh activeRoot in case set_project_root changed this chat's active workspace.
	c.activeRoot = c.r.ActiveRootFor(c.chatID)
	c.text = c.outcome.Text
	c.diagLines = c.diagnostics()
	c.spill()
	c.trimBudget()
	c.appendDiagLines()
	c.parseArgs()
	c.guardNotes()
	c.chatEcho()
	c.shield()
	content := c.contents()
	c.emitAudit()
	return &mcp.CallToolResult{
		Content:           content,
		IsError:           c.outcome.IsError,
		StructuredContent: c.outcome.Structured,
	}, nil
}

func (c *pipeCall) setup() {
	c.callID = generateCallID()
	c.start = c.r.now()
	c.cfg = c.r.Config()
	c.setupArgs()
	c.setupChat()
}

func (c *pipeCall) setupArgs() {
	if c.req != nil && c.req.Params != nil && len(bytes.TrimSpace(c.req.Params.Arguments)) > 0 {
		c.rawArgs = c.req.Params.Arguments
		return
	}
	c.rawArgs = json.RawMessage(`{}`)
}

func (c *pipeCall) setupChat() {
	chatID, explicit, handlerArgs, chatErr := extractChatID(c.rawArgs)
	c.chatID, c.explicit, c.handlerArgs, c.chatIDErr = chatID, explicit, handlerArgs, chatErr
	if chatErr != nil {
		c.ctx = chatctx.WithID(c.ctx, chatctx.DefaultID)
	} else {
		c.applyChat()
	}
	if chatctx.IsExplicitID(c.chatID) {
		c.loggedChatID = c.chatID
	}
	c.activeRoot = c.r.ActiveRootFor(c.chatID)
}

func (c *pipeCall) applyChat() {
	if c.def.Name == "get_agent_brief" && !c.explicit {
		c.chatID = chatctx.NewID()
		c.explicit = true
		c.ctx = chatctx.WithMinted(chatctx.WithID(c.ctx, c.chatID), true)
	} else {
		c.ctx = chatctx.WithID(c.ctx, c.chatID)
	}
	if c.explicit && c.r.sessions != nil {
		c.r.sessions.TouchAndHydrate(c.chatID, c.r.workspace)
	}
}

// execute runs the tool. After a wait for a snapshot it starts again, because a person can
// change files, permissions, and folders in that time.
func (c *pipeCall) execute() {
	if c.chatIDErr != nil {
		c.outcome = tools.ToolOutcome{
			IsError: true,
			Text:    fmt.Sprintf("Error: %v", c.chatIDErr),
		}
		return
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				c.panicVal = p
				c.panicStack = failure.CaptureStack(1)
				c.r.logger.Error().
					Str("tool", c.def.Name).
					Interface("panic", p).
					Str("call_id", c.callID).
					Str("chat_id", c.loggedChatID).
					Msg("panic recovered in tool execution")
			}
		}()
		c.wait = gitops.Wait{End: time.Now().Add(snapshotWait), Gone: chatctx.ClientGone(c.ctx)}
		c.ctx = gitops.ContextWithWait(c.ctx, &c.wait)
		for {
			c.wait.Again = false
			if !c.prepare() {
				c.outcome = c.def.Handler(c.ctx, c.handlerArgs)
			}
			if !c.wait.Again {
				return
			}
			c.cfg, c.activeRoot = c.r.Config(), c.r.ActiveRootFor(c.chatID)
		}
	}()
}

func (c *pipeCall) prepare() bool {
	if c.def.RequiresWrite && !c.cfg.AllowWrite {
		c.outcome = tools.ToolOutcome{
			IsError: true,
			Text:    "Error: write operations are disabled in read-only mode (allowWrite=false).",
		}
		return true
	}
	if c.def.RequiresShell && !c.cfg.AllowShell {
		c.outcome = tools.ToolOutcome{
			IsError: true,
			Text:    "Error: shell execution is disabled (allowShell=false).",
		}
		return true
	}
	if c.def.RequiresGitPush && !c.cfg.Git.AllowPush {
		c.outcome = tools.ToolOutcome{
			IsError: true,
			Text:    "Error: git push is disabled (git.allowPush=false).",
		}
		return true
	}
	if c.def.MutatesWorkspace && c.activeRoot != "" && c.r.checkpoints != nil {
		gitCtx := gitops.ContextWithEnv(c.ctx, c.r.workspace.EnvForPath(c.activeRoot))
		if c.def.Name == "write_stdin" && !tools.HasInput(c.handlerArgs) {
			// It reads or stops a command, which changes nothing.
			_ = c.r.checkpoints.StartProjectOpen(gitCtx, c.activeRoot)
		} else if err := c.r.checkpoints.RecordPreMutation(gitCtx, c.activeRoot); err != nil {
			c.outcome = tools.ToolOutcome{IsError: true, Text: "Error: " + err.Error()}
			return true
		}
	}
	return false
}

func (c *pipeCall) noteFailure() {
	if c.panicVal != nil {
		c.outcome = tools.ToolOutcome{
			IsError:         true,
			InternalFailure: true,
			Text:            fmt.Sprintf("Internal error: tool execution panicked: %v", c.panicVal),
		}
		c.r.RecordFailure(failure.Input{
			Class:     failure.ClassPanic,
			Component: "mcpserver",
			Tool:      c.def.Name,
			CallID:    c.callID,
			ChatID:    c.loggedChatID,
			Error:     fmt.Sprintf("recovered panic: %v", c.panicVal),
			Args:      c.rawArgs,
			Stack:     c.panicStack,
		})
		return
	}
	if c.outcome.InternalFailure {
		c.r.RecordFailure(failure.Input{
			Class:     failure.ClassToolInternal,
			Component: "tools",
			Tool:      c.def.Name,
			CallID:    c.callID,
			ChatID:    c.loggedChatID,
			Error:     c.outcome.Text,
			Args:      c.rawArgs,
		})
	}
}

func (c *pipeCall) diagnostics() []string {
	// Step 6: Inline LSP diagnostics on modified files (computed here, appended
	// AFTER Step 7/8 spill and budget truncation so diagnostics are never dropped).
	if c.outcome.IsError || len(c.outcome.ModifiedFiles) == 0 || c.r.lspPool == nil {
		return nil
	}
	var lines []string
	for _, mf := range c.outcome.ModifiedFiles {
		lines = append(lines, c.fileDiagLines(mf)...)
	}
	return lines
}

func (c *pipeCall) rootForFile(mf tools.ModifiedFile) string {
	wsRoot := c.activeRoot
	if c.r.workspace == nil || mf.AbsPath == "" {
		return wsRoot
	}
	resolved, rErr := c.r.workspace.ResolvePathFor(c.chatID, mf.AbsPath)
	if rErr == nil && resolved.Root != "" {
		return resolved.Root
	}
	return wsRoot
}

func (c *pipeCall) fileDiagLines(mf tools.ModifiedFile) []string {
	wsRoot := c.rootForFile(mf)
	if wsRoot == "" {
		return nil
	}
	lspRoot := lsp.ResolveProjectRoot(mf.AbsPath, wsRoot)
	diags, err := c.r.lspPool.PostEditDiagnostics(c.ctx, lspRoot, mf.AbsPath, mf.Content)
	if err != nil || len(diags) == 0 {
		return nil
	}
	var lines []string
	for _, d := range diags {
		rel := mf.RelPath
		if rel == "" {
			rel = d.RelPath
		}
		lines = append(lines, lsp.FormatDiagnostic(d, rel))
	}
	return lines
}

func (c *pipeCall) spill() {
	if c.outcome.IsError || c.outcome.SkipBudget || handlesOwnSpill(c.def.Name) {
		return
	}
	store := c.r.Artifacts()
	if store == nil || strings.Contains(c.text, "artifact://") ||
		(len(c.text) <= artifact.InlineMaxBytes && countLines(c.text) <= artifact.InlineMaxLines) {
		return
	}
	spillSession := "tool-" + c.callID
	if chatctx.IsExplicitID(c.chatID) {
		spillSession = chatctx.StorageKey(c.chatID)
	}
	ref, spillErr := store.Spill(spillSession, []byte(c.text))
	if spillErr != nil {
		return
	}
	preview, _ := budget.WindowLines(c.text, artifact.InlineMaxLines, artifact.InlineMaxBytes)
	c.text = fmt.Sprintf("%s\n\n[raw: %s]", preview, ref.URI)
}

func (c *pipeCall) trimBudget() {
	if c.outcome.SkipBudget || handlesOwnBudget(c.def.Name) {
		return
	}
	c.text, _ = budget.TruncateLines(c.text, budget.DefaultMaxLineBytes)
	c.text, _ = budget.TruncateTokens(c.text, defaultToolMaxTokens)
}

func (c *pipeCall) appendDiagLines() {
	if len(c.diagLines) == 0 {
		return
	}
	c.text += "\n\n<lsp_diagnostics>\n" + strings.Join(c.diagLines, "\n") + "\n</lsp_diagnostics>"
}

func (c *pipeCall) parseArgs() {
	_ = json.Unmarshal(c.handlerArgs, &c.parsedArgs)
	if c.parsedArgs == nil {
		c.parsedArgs = map[string]any{}
	}
	c.didMutate = isMutatingCall(c.def, c.parsedArgs)
	c.mutatedOK = c.didMutate && isSuccessfulMutation(c.def.Name, c.outcome)
}

func (c *pipeCall) guardNotes() {
	guard := c.r.GuardFor(c.ctx)
	if guard == nil || c.wait.Refused { // the answer is to try the same again
		return
	}
	if warn, _ := guard.RecordCall(c.def.Name, c.parsedArgs, c.text, c.didMutate, c.mutatedOK); warn != "" {
		c.text += "\n\n" + warn
	}
	c.mutationReminder(guard)
}

func (c *pipeCall) mutationReminder(guard *loopguard.Guard) {
	if c.outcome.IsError || !c.didMutate {
		return
	}
	hasIncomplete := false
	if c.r.memoryStore != nil && c.activeRoot != "" {
		hasIncomplete = c.r.memoryStore.HasIncompletePlanForChat(c.activeRoot, c.chatID)
	}
	if reminder := guard.RecordMutation(c.def.Name, hasIncomplete); reminder != "" {
		c.text += "\n\n" + reminder
	}
}

func (c *pipeCall) chatEcho() {
	if c.chatIDErr != nil {
		return
	}
	if chatctx.IsExplicitID(c.chatID) {
		c.text += "\n\n[chat: " + c.chatID + "]"
		return
	}
	if c.def.Name == "get_agent_brief" || c.r.sessions == nil {
		return
	}
	if activeChats := c.r.sessions.RecentActiveExplicitCount(); activeChats >= 2 {
		c.text += fmt.Sprintf(
			"\n\n[WARN: chat_id omitted while %d chats are active; pass chat_id=\"...\" from your latest [chat: ...] tag or %s]",
			activeChats,
			chatctx.SandboxIDFile,
		)
	}
}

func (c *pipeCall) shield() {
	if !c.cfg.ShieldSecrets {
		return
	}
	if c.r.vault != nil {
		c.text, _ = c.r.vault.MaskString(c.text)
	} else {
		c.text, _ = secretshield.MaskString(c.text)
	}
	if c.outcome.Structured != nil {
		c.outcome.Structured = maskStructuredContent(c.r.vault, c.outcome.Structured)
	}
}

func (c *pipeCall) contents() []mcp.Content {
	contentList := make([]mcp.Content, 0, 1+len(c.outcome.Images))
	contentList = append(contentList, &mcp.TextContent{Text: c.text})
	for _, img := range c.outcome.Images {
		if img != nil {
			contentList = append(contentList, img)
		}
	}
	return contentList
}

func (c *pipeCall) emitAudit() {
	durationMs := c.r.now().Sub(c.start).Milliseconds()
	status := "ok"
	errField := ""
	if c.outcome.IsError {
		status = "error"
		errField = truncateRunes(c.text, maxAuditSummaryRunes)
	}
	ev := audit.Event{
		Timestamp:  c.r.now().UTC(),
		CallID:     c.callID,
		ChatID:     c.loggedChatID,
		Category:   "tool",
		Tool:       c.def.Name,
		Action:     "call",
		Status:     status,
		Workspace:  c.activeRoot,
		Summary:    summarizeOutcome(c.def.Name, c.text),
		Error:      errField,
		DurationMs: durationMs,
	}
	live := liveEventBuilder{
		runtime:       c.r,
		shieldSecrets: c.cfg.ShieldSecrets,
		args:          c.parsedArgs,
		outcome:       &c.outcome,
	}
	live.emitAuditAndLive(ev, c.diagLines)
}

// BuildMiddlewareHandler wraps a native tool definition in the full 10-step
// middleware pipeline using live runtime configuration on every call.
func BuildMiddlewareHandler(r *Runtime, def tools.ToolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		c := &pipeCall{r: r, def: def, ctx: ctx, req: req}
		return c.run()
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

func objectArgs(rawArgs json.RawMessage) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

func extractChatID(rawArgs json.RawMessage) (chatID string, explicit bool, stripped json.RawMessage, err error) {
	if !bytes.Contains(rawArgs, []byte(chatctx.ParamName)) {
		return chatctx.DefaultID, false, rawArgs, nil
	}
	obj, ok := objectArgs(rawArgs)
	if !ok {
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
