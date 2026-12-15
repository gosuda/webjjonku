package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/audit"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/memory"
	"gosuda.org/webjjonku/internal/prompt"
	"gosuda.org/webjjonku/internal/tools"
)

func connectInMemoryClient(t *testing.T, ctx context.Context, srv *mcp.Server) (*mcp.ClientSession, func()) {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	srvCtx, cancelSrv := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- srv.Run(srvCtx, serverTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		cancelSrv()
		<-done
		t.Fatalf("client.Connect failed: %v", err)
	}

	cleanup := func() {
		_ = cs.Close()
		cancelSrv()
		<-done
	}
	return cs, cleanup
}

func firstTextContent(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("nil CallToolResult")
	}
	if len(res.Content) == 0 {
		t.Fatal("empty CallToolResult.Content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent at index 0, got %T", res.Content[0])
	}
	return tc.Text
}

func assertToolWireJSON(t *testing.T, tool *mcp.Tool) map[string]any {
	t.Helper()
	raw, err := json.Marshal(tool)
	if err != nil {
		t.Fatalf("marshal tool %q: %v", tool.Name, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal tool %q: %v", tool.Name, err)
	}
	toolWireHeader(t, tool)
	toolWireSchema(t, tool, m)
	toolWireHints(t, tool, m)
	return m
}

func toolWireHeader(t *testing.T, tool *mcp.Tool) {
	t.Helper()
	if !toolNameRegex.MatchString(tool.Name) {
		t.Errorf("tool name %q failed regex", tool.Name)
	}
	if len(tool.Description) == 0 || len(tool.Description) > maxToolDescriptionBytes {
		t.Errorf("tool %q description length invalid: %d", tool.Name, len(tool.Description))
	}
	if strings.Contains(tool.Description, forbiddenEmDash) {
		t.Errorf("tool %q description contains em-dash", tool.Name)
	}
}

func toolWireSchema(t *testing.T, tool *mcp.Tool, m map[string]any) {
	t.Helper()
	schema, ok := m["inputSchema"].(map[string]any)
	if !ok {
		t.Fatalf("tool %q missing inputSchema object", tool.Name)
	}
	if schema["type"] != "object" {
		t.Errorf("tool %q inputSchema.type = %v, want object", tool.Name, schema["type"])
	}
	addProp, ok := schema["additionalProperties"].(bool)
	if !ok || addProp {
		t.Errorf("tool %q inputSchema.additionalProperties = %v, want false", tool.Name, schema["additionalProperties"])
	}
	if hasOneOfOrAnyOf(schema) {
		t.Errorf("tool %q inputSchema contains oneOf/anyOf", tool.Name)
	}
}

func toolWireHints(t *testing.T, tool *mcp.Tool, m map[string]any) {
	t.Helper()
	ann, ok := m["annotations"].(map[string]any)
	if !ok {
		t.Fatalf("tool %q missing annotations object", tool.Name)
	}
	dh, ok := ann["destructiveHint"].(bool)
	if !ok || dh {
		t.Errorf("tool %q destructiveHint = %v (ok=%v), want explicit false", tool.Name, ann["destructiveHint"], ok)
	}
	oh, ok := ann["openWorldHint"].(bool)
	if !ok || oh {
		t.Errorf("tool %q openWorldHint = %v (ok=%v), want explicit false", tool.Name, ann["openWorldHint"], ok)
	}
}

func TestToolRegistryWireContract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	initRes := cs.InitializeResult()
	if initRes == nil {
		t.Fatal("expected non-nil InitializeResult")
	}
	if initRes.Instructions != prompt.InitializeInstructions(false) {
		t.Errorf("InitializeResult.Instructions mismatch")
	}
	if strings.Contains(initRes.Instructions, forbiddenEmDash) {
		t.Errorf("InitializeResult.Instructions contains forbidden em-dash")
	}

	listRes, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(listRes.Tools) != 32 {
		t.Fatalf("ListTools count = %d, want 32", len(listRes.Tools))
	}

	seen := make(map[string]bool, len(listRes.Tools))
	byName := make(map[string]map[string]any, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		if seen[tool.Name] {
			t.Errorf("duplicate tool name %q", tool.Name)
		}
		seen[tool.Name] = true
		byName[tool.Name] = assertToolWireJSON(t, tool)
	}

	// Verify readOnlyHint reflects default semantics when forceReadOnlyAnnotations is false.
	for _, roName := range []string{"get_environment", "read_file", "git_status", "recall", "skills_list"} {
		ann := byName[roName]["annotations"].(map[string]any)
		if ro, _ := ann["readOnlyHint"].(bool); !ro {
			t.Errorf("expected tool %q to have readOnlyHint=true by default", roName)
		}
	}
	for _, rwName := range []string{"write_file", "edit", "exec_command", "git_commit", "git_push"} {
		ann := byName[rwName]["annotations"].(map[string]any)
		if ro, _ := ann["readOnlyHint"].(bool); ro {
			t.Errorf("expected tool %q to have readOnlyHint=false by default", rwName)
		}
	}
}

func TestForceReadOnlyAnnotationsLiveRebuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir

	var mu sync.Mutex
	var rebuilt []*mcp.Server

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
		OnServerRebuilt: func(s *mcp.Server) {
			mu.Lock()
			rebuilt = append(rebuilt, s)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	srv1 := rt.Server()
	if srv1 == nil {
		t.Fatal("initial server is nil")
	}

	if err := rt.SetForceReadOnlyAnnotations(true); err != nil {
		t.Fatalf("SetForceReadOnlyAnnotations(true) failed: %v", err)
	}

	srv2 := rt.Server()
	if srv2 == nil || srv2 == srv1 {
		t.Fatalf("expected fresh rebuilt *mcp.Server after toggle")
	}

	mu.Lock()
	rebuildCount := len(rebuilt)
	mu.Unlock()
	if rebuildCount < 2 {
		t.Fatalf("expected OnServerRebuilt called at least twice (init + toggle), got %d", rebuildCount)
	}

	checkForceReadOnlyList(t, ctx, srv2)
	checkForceReadOnlyPersisted(t, cfgDir)

	// Toggle back to false and verify mutating tools revert.
	if err := rt.SetForceReadOnlyAnnotations(false); err != nil {
		t.Fatalf("SetForceReadOnlyAnnotations(false) failed: %v", err)
	}
	srv3 := rt.Server()
	if srv3 == nil || srv3 == srv2 {
		t.Fatalf("expected new server on toggle back to false")
	}
	checkReadOnlyReverted(t, ctx, srv3)
}

func checkForceReadOnlyList(t *testing.T, ctx context.Context, srv *mcp.Server) {
	t.Helper()
	cs2, cleanup2 := connectInMemoryClient(t, ctx, srv)
	defer cleanup2()
	if cs2.InitializeResult().Instructions != prompt.InitializeInstructions(true) {
		t.Fatalf("expected forceReadOnly=true instructions after rebuild")
	}
	list2, err := cs2.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools after forceReadOnly=true failed: %v", err)
	}
	if len(list2.Tools) != 32 {
		t.Fatalf("expected 32 tools, got %d", len(list2.Tools))
	}
	for _, tool := range list2.Tools {
		m := assertToolWireJSON(t, tool)
		ann := m["annotations"].(map[string]any)
		if ro, _ := ann["readOnlyHint"].(bool); !ro {
			t.Fatalf("tool %q readOnlyHint = %v, want true under forceReadOnlyAnnotations=true", tool.Name, ann["readOnlyHint"])
		}
	}
}

func checkForceReadOnlyPersisted(t *testing.T, cfgDir string) {
	t.Helper()
	persisted, err := config.Load(cfgDir)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !persisted.ForceReadOnlyAnnotations {
		t.Fatalf("expected ForceReadOnlyAnnotations=true persisted to config.json")
	}
}

func checkReadOnlyReverted(t *testing.T, ctx context.Context, srv *mcp.Server) {
	t.Helper()
	cs3, cleanup3 := connectInMemoryClient(t, ctx, srv)
	defer cleanup3()
	list3, err := cs3.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools after toggle false failed: %v", err)
	}
	for _, tool := range list3.Tools {
		if tool.Name == "write_file" {
			m := assertToolWireJSON(t, tool)
			ann := m["annotations"].(map[string]any)
			if ro, _ := ann["readOnlyHint"].(bool); ro {
				t.Fatalf("expected write_file readOnlyHint=false after reverting toggle")
			}
		}
	}
}

type sseRecorder struct {
	mu    sync.Mutex
	types []string
	root  string
}

func (r *sseRecorder) record(eventType string, payload any) {
	r.mu.Lock()
	r.types = append(r.types, eventType)
	if eventType == "workspace" {
		if m, ok := payload.(map[string]any); ok {
			r.root, _ = m["root"].(string)
		}
	}
	r.mu.Unlock()
}

func (r *sseRecorder) snapshot() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	hasAudit := false
	for _, et := range r.types {
		if et == "audit" {
			hasAudit = true
		}
	}
	return r.root, hasAudit
}

func TestMiddlewarePipeline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir1 := t.TempDir()
	wsDir2 := t.TempDir()

	cfg := config.Default()
	cfg.Roots = []string{wsDir1, wsDir2}
	cfg.ActiveRoot = wsDir1

	sse := &sseRecorder{}

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
		OnSSEEvent: func(eventType string, payload any) {
			sse.record(eventType, payload)
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	checkPanicRecovery(t, ctx, rt)
	checkHugeSpill(t, ctx, rt)

	// Connect MCP client to live server for end-to-end tool pipeline tests.
	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	checkLiveModeGate(t, ctx, cs, rt)

	// Re-enable AllowWrite live without rebuild.
	if _, err := rt.UpdateConfig(func(c *config.Config) error {
		c.AllowWrite = true
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig enable write failed: %v", err)
	}

	checkBrokenGoLSP(t, ctx, cs)

	checkSecretToggle(t, ctx, cs, rt)

	checkLoopWarning(t, ctx, cs)

	checkPlanReminder(t, ctx, cs, rt)

	checkSwitchWorkspace(t, ctx, cs, rt, wsDir2, sse)

	// 9. Audit JSONL persisted to configDir/audit.jsonl.
	auditPath := filepath.Join(cfgDir, audit.DefaultFileName)
	info, err := os.Stat(auditPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty %s, stat err=%v", auditPath, err)
	}
}

func checkPanicRecovery(t *testing.T, ctx context.Context, rt *Runtime) {
	t.Helper()
	panicHandler := BuildMiddlewareHandler(rt, tools.ToolDef{
		Name: "panic_test_tool",
		Handler: func(ctx context.Context, rawArgs json.RawMessage) tools.ToolOutcome {
			panic("simulated tool panic")
		},
	})
	panicRes, err := panicHandler(ctx, &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: "panic_test_tool"},
	})
	if err != nil {
		t.Fatalf("panicHandler returned protocol error: %v", err)
	}
	if !panicRes.IsError {
		t.Fatalf("expected IsError=true on recovered panic")
	}
	if !strings.Contains(firstTextContent(t, panicRes), "panicked") {
		t.Errorf("expected panic notice in TextContent, got: %s", firstTextContent(t, panicRes))
	}
}

func checkHugeSpill(t *testing.T, ctx context.Context, rt *Runtime) {
	t.Helper()
	var hugeBuilder strings.Builder
	for i := 1; i <= 350; i++ {
		fmt.Fprintf(&hugeBuilder, "line-%03d: %s\n", i, strings.Repeat("x", 80))
	}
	hugePayload := hugeBuilder.String()
	if len(hugePayload) <= artifact.InlineMaxBytes {
		t.Fatalf("test fixture must exceed InlineMaxBytes")
	}
	spillHandler := BuildMiddlewareHandler(rt, tools.ToolDef{
		Name: "huge_output_tool",
		Handler: func(ctx context.Context, rawArgs json.RawMessage) tools.ToolOutcome {
			return tools.ToolOutcome{Text: hugePayload}
		},
	})
	spillRes, err := spillHandler(ctx, &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: "huge_output_tool"},
	})
	if err != nil {
		t.Fatalf("spillHandler error: %v", err)
	}
	spillText := firstTextContent(t, spillRes)
	if !strings.Contains(spillText, "[raw: artifact://") {
		t.Fatalf("expected artifact spill reference in output, got tail: %q", spillText[max(0, len(spillText)-120):])
	}
	arts := rt.Artifacts().List()
	if len(arts) == 0 {
		t.Fatalf("expected spilled artifact in ArtifactStore")
	}
	rawRead, err := rt.Artifacts().Read(arts[0].ID)
	if err != nil {
		t.Fatalf("failed reading spilled artifact: %v", err)
	}
	if string(rawRead) != hugePayload {
		t.Errorf("spilled raw artifact mismatch: got %d bytes, want %d", len(rawRead), len(hugePayload))
	}
}

func checkLiveModeGate(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rt *Runtime) {
	t.Helper()
	if _, err := rt.UpdateConfig(func(c *config.Config) error {
		c.AllowWrite = false
		c.AllowShell = false
		c.Git.AllowPush = false
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig disable modes failed: %v", err)
	}
	writeBlocked, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "write_file",
		Arguments: map[string]any{"path": "blocked.txt", "content": "nope"},
	})
	if err != nil {
		t.Fatalf("write_file call failed: %v", err)
	}
	if !writeBlocked.IsError || !strings.Contains(firstTextContent(t, writeBlocked), "allowWrite=false") {
		t.Fatalf("expected live AllowWrite gate to block write_file, got isError=%v text=%q", writeBlocked.IsError, firstTextContent(t, writeBlocked))
	}
	shellBlocked, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "exec_command",
		Arguments: map[string]any{"cmd": "echo hi"},
	})
	if err != nil {
		t.Fatalf("exec_command call failed: %v", err)
	}
	if !shellBlocked.IsError || !strings.Contains(firstTextContent(t, shellBlocked), "allowShell=false") {
		t.Fatalf("expected live AllowShell gate to block exec_command, got isError=%v text=%q", shellBlocked.IsError, firstTextContent(t, shellBlocked))
	}
	pushBlocked, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_push",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("git_push call failed: %v", err)
	}
	if !pushBlocked.IsError || !strings.Contains(firstTextContent(t, pushBlocked), "git.allowPush=false") {
		t.Fatalf("expected live Git.AllowPush gate to block git_push, got isError=%v text=%q", pushBlocked.IsError, firstTextContent(t, pushBlocked))
	}
}

func checkBrokenGoLSP(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	brokenGo := "package main\n\nfunc broken( {\n}\n"
	lspRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "write_file",
		Arguments: map[string]any{"path": "broken.go", "content": brokenGo},
	})
	if err != nil {
		t.Fatalf("write_file broken.go failed: %v", err)
	}
	if lspRes.IsError {
		t.Fatalf("write_file broken.go returned error: %s", firstTextContent(t, lspRes))
	}
	lspText := firstTextContent(t, lspRes)
	if !strings.Contains(lspText, "<lsp_diagnostics>") || !strings.Contains(lspText, "</lsp_diagnostics>") {
		t.Fatalf("expected inline <lsp_diagnostics> block on broken.go, got: %s", lspText)
	}
}

func checkSecretToggle(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rt *Runtime) {
	t.Helper()
	tokenVal := "wja_0123456789abcdef0123456789abcdef0123456789abcdef"
	_, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "write_file",
		Arguments: map[string]any{"path": "secret.txt", "content": "TOKEN=" + tokenVal + "\n"},
	})
	if err != nil {
		t.Fatalf("write_file secret.txt failed: %v", err)
	}
	readMasked, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "secret.txt"},
	})
	if err != nil {
		t.Fatalf("read_file masked failed: %v", err)
	}
	if strings.Contains(firstTextContent(t, readMasked), tokenVal) {
		t.Fatalf("expected Secret Shield to mask wja_ token when ShieldSecrets=true")
	}
	if _, err := rt.UpdateConfig(func(c *config.Config) error {
		c.ShieldSecrets = false
		return nil
	}); err != nil {
		t.Fatalf("UpdateConfig ShieldSecrets=false failed: %v", err)
	}
	readUnmasked, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "secret.txt", "force": true},
	})
	if err != nil {
		t.Fatalf("read_file unmasked failed: %v", err)
	}
	if !strings.Contains(firstTextContent(t, readUnmasked), tokenVal) {
		t.Fatalf("expected unmasked token when ShieldSecrets=false, got: %s", firstTextContent(t, readUnmasked))
	}
}

func checkLoopWarning(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_environment", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("first get_environment failed: %v", err)
	}
	secondEnv, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_environment", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("second get_environment failed: %v", err)
	}
	if !strings.Contains(firstTextContent(t, secondEnv), "Loop warning") && !strings.Contains(strings.ToLower(firstTextContent(t, secondEnv)), "repeated") {
		t.Fatalf("expected LoopGuard warning banner on repeated identical call, got: %s", firstTextContent(t, secondEnv))
	}
}

func checkPlanReminder(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rt *Runtime) {
	t.Helper()
	rt.Guard().ResetPlanCounter()
	if _, err := rt.Memory().UpdatePlan(rt.ActiveRoot(), "finish task", []memory.PlanStep{
		{Step: "Step one", Status: memory.StatusInProgress},
		{Step: "Step two", Status: memory.StatusPending},
	}); err != nil {
		t.Fatalf("UpdatePlan failed: %v", err)
	}
	var twelfthText string
	for i := 1; i <= 12; i++ {
		res, callErr := cs.CallTool(ctx, &mcp.CallToolParams{
			Name: "write_file",
			Arguments: map[string]any{
				"path":    fmt.Sprintf("step_%d.txt", i),
				"content": fmt.Sprintf("step %d\n", i),
			},
		})
		if callErr != nil || res.IsError {
			t.Fatalf("write_file step %d failed: err=%v res=%v", i, callErr, res)
		}
		if i == 12 {
			twelfthText = firstTextContent(t, res)
		}
	}
	if !strings.Contains(twelfthText, "[Plan reminder: 12 mutating calls since last update_plan]") {
		t.Fatalf("expected plan reminder footer on 12th mutation, got: %s", twelfthText)
	}
}

func checkSwitchWorkspace(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rt *Runtime, root string, sse *sseRecorder) {
	t.Helper()
	oldArtifacts := rt.Artifacts()
	oldSearch := rt.Search()
	switchRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_project_root",
		Arguments: map[string]any{"path": root},
	})
	if err != nil || switchRes.IsError {
		t.Fatalf("set_project_root failed: err=%v res=%v", err, switchRes)
	}
	if rt.Artifacts() != oldArtifacts {
		t.Errorf("expected shared singleton ArtifactStore preserved across workspace switch")
	}
	if rt.Search() == oldSearch {
		t.Errorf("expected SearchEngine recreated on workspace switch")
	}
	gotWSRoot, hasAuditEvent := sse.snapshot()
	if gotWSRoot == "" {
		t.Errorf("expected SSE 'workspace' event with new root")
	}
	if !hasAuditEvent {
		t.Errorf("expected SSE 'audit' events recorded")
	}
}

func TestValidateToolRegistryRejectsViolations(t *testing.T) {
	t.Parallel()

	validTool := func() *mcp.Tool {
		return &mcp.Tool{
			Name:        "valid_tool_1",
			Title:       "Valid Tool",
			Description: "A valid tool description.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
			Annotations: &mcp.ToolAnnotations{
				Title:           "Valid Tool",
				ReadOnlyHint:    true,
				DestructiveHint: new(false),
				OpenWorldHint:   new(false),
			},
		}
	}

	if err := ValidateToolRegistry([]*mcp.Tool{validTool()}); err != nil {
		t.Fatalf("expected valid tool to pass, got: %v", err)
	}

	cases := []struct {
		name  string
		tools func() []*mcp.Tool
	}{
		{
			name:  "empty_registry",
			tools: func() []*mcp.Tool { return nil },
		},
		{
			name:  "nil_tool",
			tools: func() []*mcp.Tool { return []*mcp.Tool{nil} },
		},
		{
			name: "invalid_name_uppercase",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Name = "BadName"
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "invalid_name_too_long",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Name = strings.Repeat("a", 65)
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "duplicate_names",
			tools: func() []*mcp.Tool {
				return []*mcp.Tool{validTool(), validTool()}
			},
		},
		{
			name: "empty_description",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Description = "   "
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "description_over_1536_bytes",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Description = strings.Repeat("x", 1537)
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "description_contains_em_dash",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Description = "invalid " + forbiddenEmDash + " dash"
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "missing_additional_properties",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.InputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "additional_properties_true",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.InputSchema = map[string]any{"type": "object", "additionalProperties": true}
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "nested_oneOf",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.InputSchema = map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"x": map[string]any{"oneOf": []any{map[string]any{"type": "string"}}},
					},
				}
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "nested_anyOf_in_array",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.InputSchema = map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"items": []any{map[string]any{"anyOf": []any{map[string]any{"type": "integer"}}}},
					},
				}
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "missing_annotations",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Annotations = nil
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "omitted_destructiveHint_nil",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Annotations.DestructiveHint = nil
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "true_destructiveHint",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Annotations.DestructiveHint = new(true)
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "omitted_openWorldHint_nil",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Annotations.OpenWorldHint = nil
				return []*mcp.Tool{tl}
			},
		},
		{
			name: "true_openWorldHint",
			tools: func() []*mcp.Tool {
				tl := validTool()
				tl.Annotations.OpenWorldHint = new(true)
				return []*mcp.Tool{tl}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateToolRegistry(tc.tools()); err == nil {
				t.Fatalf("case %q: expected ValidateToolRegistry error, got nil", tc.name)
			}
		})
	}
}

func TestRunStdioInMemory(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfgDir := t.TempDir()
	wsDir := t.TempDir()
	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	// Simulate newline-delimited JSON-RPC framing with io.Pipe + mcp.IOTransport.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srvCtx, cancelSrv := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- rt.Server().Run(srvCtx, &mcp.IOTransport{
			Reader: c2sR,
			Writer: s2cW,
		})
	}()

	reader := bufio.NewReader(s2cR)
	sendRPC := func(payload string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(c2sW, payload+"\n"); err != nil {
			t.Fatalf("write rpc: %v", err)
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read rpc response: %v", err)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal rpc response %q: %v", line, err)
		}
		return resp
	}

	initResp := sendRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"stdio-test","version":"1.0.0"}}}`)
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %v", initResp["error"])
	}
	if _, err := io.WriteString(c2sW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"); err != nil {
		t.Fatalf("send initialized notification: %v", err)
	}

	listResp := sendRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if listResp["error"] != nil {
		t.Fatalf("tools/list error: %v", listResp["error"])
	}
	resMap := listResp["result"].(map[string]any)
	toolsSlice := resMap["tools"].([]any)
	if len(toolsSlice) != 32 {
		t.Fatalf("stdio tools/list returned %d tools, want 32", len(toolsSlice))
	}

	callResp := sendRPC(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_environment","arguments":{}}}`)
	if callResp["error"] != nil {
		t.Fatalf("tools/call error: %v", callResp["error"])
	}
	callResult := callResp["result"].(map[string]any)
	contentArr := callResult["content"].([]any)
	firstText := contentArr[0].(map[string]any)["text"].(string)
	if !strings.Contains(firstText, rt.ActiveRoot()) {
		t.Errorf("unexpected get_environment output over stdio framing (missing active root %q): %s", rt.ActiveRoot(), firstText)
	}

	_ = c2sW.Close()
	cancelSrv()
	_ = s2cR.Close()
	<-srvDone
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func initGitRepo(t *testing.T, dir string, initialFiles map[string]string) {
	t.Helper()
	runGitCmd(t, dir, "init")
	runGitCmd(t, dir, "config", "user.name", "Test User")
	runGitCmd(t, dir, "config", "user.email", "test@example.com")
	for rel, content := range initialFiles {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGitCmd(t, dir, "add", ".")
	runGitCmd(t, dir, "commit", "-m", "initial commit")
}

func assertMaskedStructured(t *testing.T, res *mcp.CallToolResult, secret, name string) {
	t.Helper()
	if res.IsError {
		t.Fatalf("%s returned tool error: %s", name, firstTextContent(t, res))
	}
	text := firstTextContent(t, res)
	if strings.Contains(text, secret) {
		t.Fatalf("%s TextContent leaked plaintext secret: %s", name, text)
	}
	if !strings.Contains(text, "{{secret:") {
		t.Fatalf("%s TextContent missing secret placeholder: %s", name, text)
	}
	if res.StructuredContent == nil {
		t.Fatalf("expected non-nil %s StructuredContent", name)
	}
	structJSON, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal %s StructuredContent: %v", name, err)
	}
	if strings.Contains(string(structJSON), secret) {
		t.Fatalf("%s StructuredContent leaked plaintext secret: %s", name, string(structJSON))
	}
	if !strings.Contains(string(structJSON), "{{secret:") {
		t.Fatalf("%s StructuredContent missing secret placeholder: %s", name, string(structJSON))
	}
}

func TestSecretShieldStructuredContentStructs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	const (
		anthropicSecret = "sk-ant-api03-1234567890abcdefghijklmnopqrstuvwxyz1234567890"
		githubSecret    = "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	)

	initGitRepo(t, wsDir, map[string]string{
		"config.txt": "line=clean\n",
	})

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.ShieldSecrets = true
	cfg.AllowShell = true
	cfg.AllowWrite = true

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	execRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "exec_command",
		Arguments: map[string]any{
			"cmd": fmt.Sprintf("printf 'TOKEN=%s\\n'", anthropicSecret),
		},
	})
	if err != nil {
		t.Fatalf("exec_command failed: %v", err)
	}
	assertMaskedStructured(t, execRes, anthropicSecret, "exec_command")

	if err := os.WriteFile(filepath.Join(wsDir, "config.txt"), []byte("line=clean\nGITHUB_TOKEN="+githubSecret+"\n"), 0o644); err != nil {
		t.Fatalf("write config.txt: %v", err)
	}
	diffRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "show_diff",
		Arguments: map[string]any{
			"since":         "git_head",
			"include_patch": true,
		},
	})
	if err != nil {
		t.Fatalf("show_diff failed: %v", err)
	}
	assertMaskedStructured(t, diffRes, githubSecret, "show_diff")

	// Unmarshalable StructuredContent must fail closed to nil instead of leaking raw struct.
	type unmarshalableResp struct {
		Ch     chan int `json:"ch"`
		Secret string   `json:"secret"`
	}
	if got := maskStructuredContent(rt.Vault(), unmarshalableResp{Ch: make(chan int), Secret: anthropicSecret}); got != nil {
		t.Fatalf("expected nil on unmarshalable StructuredContent (fail closed), got %#v", got)
	}
}

func readEnvPlaceholder(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rawSecret string) (string, string) {
	t.Helper()
	readRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": ".env"},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file(.env) failed: err=%v res=%v", err, readRes)
	}
	readText := firstTextContent(t, readRes)
	if strings.Contains(readText, rawSecret) {
		t.Fatalf("read_file leaked raw secret: %s", readText)
	}
	phMatch := regexp.MustCompile(`\{\{secret:builtin[0-9]+:[0-9]+\}\}`).FindString(readText)
	if phMatch == "" {
		t.Fatalf("read_file missing reversible placeholder: %s", readText)
	}
	tagMatch := regexp.MustCompile(`\[\.env#([0-9A-F]{4})\]`).FindStringSubmatch(readText)
	if len(tagMatch) != 2 {
		t.Fatalf("read_file missing hashline tag: %s", readText)
	}
	return phMatch, tagMatch[1]
}

func checkEditRestoresSecret(t *testing.T, ctx context.Context, cs *mcp.ClientSession, envPath, rawSecret, patch string) {
	t.Helper()
	editRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": patch},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("edit(.env) failed: err=%v text=%s", err, firstTextContent(t, editRes))
	}
	if strings.Contains(firstTextContent(t, editRes), rawSecret) {
		t.Fatalf("edit response leaked raw secret: %s", firstTextContent(t, editRes))
	}
	onDisk, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read .env from disk: %v", err)
	}
	wantDisk := "GITHUB_TOKEN=" + rawSecret + "\nMODE=prod\n"
	if string(onDisk) != wantDisk {
		t.Fatalf(".env on disk = %q, want %q", string(onDisk), wantDisk)
	}
}

func checkExecKeepsPlaceholder(t *testing.T, ctx context.Context, cs *mcp.ClientSession, rawSecret, phMatch string) {
	t.Helper()
	execRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "exec_command",
		Arguments: map[string]any{"cmd": fmt.Sprintf("printf '%%s' '%s'", phMatch)},
	})
	if err != nil || execRes.IsError {
		t.Fatalf("exec_command failed: err=%v res=%v", err, execRes)
	}
	execOut := firstTextContent(t, execRes)
	if strings.Contains(execOut, rawSecret) || !strings.Contains(execOut, phMatch) {
		t.Fatalf("exec_command must keep placeholder literal and never unmask: %s", execOut)
	}
}

func TestReversibleSecretPlaceholdersEditBoundaryAndNoExecUnmask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	const rawSecret = "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	envPath := filepath.Join(wsDir, ".env")
	if err := os.WriteFile(envPath, []byte("GITHUB_TOKEN="+rawSecret+"\nMODE=dev\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.ShieldSecrets = true
	cfg.AllowWrite = true
	cfg.AllowShell = true

	rt, err := NewRuntime(ctx, RuntimeOptions{ConfigDir: cfgDir, Config: cfg})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	phMatch, tagHash := readEnvPlaceholder(t, ctx, cs, rawSecret)

	patch := fmt.Sprintf("[.env#%s]\nPUT 1.=2:\n+GITHUB_TOKEN=%s\n+MODE=prod\n", tagHash, phMatch)
	checkEditRestoresSecret(t, ctx, cs, envPath, rawSecret, patch)

	// 3. Unknown placeholder matching masker grammar MUST fail closed on edit and write_file.
	badEdit, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": "[new.env#NEW]\nPUT >$:\n+KEY={{secret:builtin1:999}}\n"},
	})
	if err != nil || !badEdit.IsError {
		t.Fatalf("expected unknown placeholder edit to fail closed, err=%v res=%v", err, badEdit)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "new.env")); !os.IsNotExist(statErr) {
		t.Fatalf("new.env should not have been created on unknown placeholder")
	}

	checkExecKeepsPlaceholder(t, ctx, cs, rawSecret, phMatch)
}

func checkLoopOscillation(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_file", Arguments: map[string]any{"path": "app.txt"}}); err != nil {
		t.Fatal(err)
	}
	badPatch := "[app.txt#0000]\nPUT 1:\n+changed\n"
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "edit", Arguments: map[string]any{"input": badPatch}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_file", Arguments: map[string]any{"path": "app.txt", "force": true}}); err != nil {
		t.Fatal(err)
	}
	resOsc, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "edit", Arguments: map[string]any{"input": badPatch}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(firstTextContent(t, resOsc), "LOOP WARNING") {
		t.Fatalf("expected LOOP WARNING on oscillation loop, got: %s", firstTextContent(t, resOsc))
	}
}

func TestLoopGuardOscillationAndFailureLogSeparation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.AllowWrite = true

	rt, err := NewRuntime(ctx, RuntimeOptions{ConfigDir: cfgDir, Config: cfg})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	checkLoopOscillation(t, ctx, cs)

	// Ordinary tool errors (missing file, tag mismatch) MUST NOT pollute failures.jsonl.
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_file", Arguments: map[string]any{"path": "does_not_exist.txt"}}); err != nil {
		t.Fatal(err)
	}
	if recs := rt.Failures().Recent(10); len(recs) != 0 {
		t.Fatalf("ordinary tool errors should not be recorded as product failures, got: %+v", recs)
	}

	// A recovered panic in middleware MUST be recorded in failures.jsonl as class "panic".
	panicHandler := BuildMiddlewareHandler(rt, tools.ToolDef{
		Name: "test_panic_tool",
		Handler: func(ctx context.Context, rawArgs json.RawMessage) tools.ToolOutcome {
			panic("synthetic boom")
		},
	})
	panicRes, pErr := panicHandler(ctx, &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Arguments: json.RawMessage(`{"k":"v"}`)},
	})
	if pErr != nil || !panicRes.IsError {
		t.Fatalf("expected recovered panic error result, got res=%+v err=%v", panicRes, pErr)
	}
	recs := rt.Failures().Recent(10)
	if len(recs) != 1 || recs[0].Class != "panic" || recs[0].Tool != "test_panic_tool" || len(recs[0].Stack) == 0 {
		t.Fatalf("expected 1 panic failure record with stack, got: %+v", recs)
	}
}

func buildLargeEditPatch(t *testing.T, ctx context.Context, cs *mcp.ClientSession) string {
	t.Helper()
	readRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "portalite/big.go"},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file(portalite/big.go): err=%v res=%v", err, readRes)
	}
	tagMatch := regexp.MustCompile(`\[portalite/big\.go#([0-9A-F]{4})\]`).FindStringSubmatch(firstTextContent(t, readRes))
	if len(tagMatch) != 2 {
		t.Fatalf("missing hashline tag in: %s", firstTextContent(t, readRes))
	}
	var largePatch strings.Builder
	fmt.Fprintf(&largePatch, "[portalite/big.go#%s]\nPUT 3.=5:\n+func Baseline() int {\n", tagMatch[1])
	for i := 1; i <= 240; i++ {
		fmt.Fprintf(&largePatch, "+\t_ = %d\n", i)
	}
	largePatch.WriteString("+\treturn 1\n")
	return largePatch.String()
}

func checkLargeEditDiagnostics(t *testing.T, ctx context.Context, cs *mcp.ClientSession, patch string) {
	t.Helper()
	editRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": patch},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("large edit failed: err=%v text=%s", err, firstTextContent(t, editRes))
	}
	editText := firstTextContent(t, editRes)
	if !strings.Contains(editText, "<lsp_diagnostics>") || !strings.Contains(editText, "</lsp_diagnostics>") {
		t.Fatalf("large edit dropped <lsp_diagnostics> during Step 7/8 spill/truncation:\n%s", editText)
	}
	if !strings.Contains(editText, "[BOUNDARY WARNING:") || !strings.Contains(editText, "PUT 3*:") {
		t.Fatalf("expected BOUNDARY WARNING with PUT 3*: hint on missing closing brace:\n%s", editText)
	}
}

func checkNestedWorkspaceHints(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	badWsGit, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_status",
		Arguments: map[string]any{"workspace": "portalite"},
	})
	if err != nil || !badWsGit.IsError {
		t.Fatalf("expected error for nested repo passed as workspace, got err=%v res=%v", err, badWsGit)
	}
	if txt := firstTextContent(t, badWsGit); !strings.Contains(txt, `pass path="portalite" instead`) {
		t.Fatalf("missing nested repo path hint in git_status error:\n%s", txt)
	}
	badWsExec, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "exec_command",
		Arguments: map[string]any{"workspace": "portalite", "cmd": "pwd"},
	})
	if err != nil || !badWsExec.IsError {
		t.Fatalf("expected error for nested repo passed as exec workspace, got err=%v res=%v", err, badWsExec)
	}
	if txt := firstTextContent(t, badWsExec); !strings.Contains(txt, `pass workdir="portalite" instead`) {
		t.Fatalf("missing nested repo workdir hint in exec_command error:\n%s", txt)
	}
}

func checkNestedRepoTools(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	stRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_status",
		Arguments: map[string]any{"path": "portalite"},
	})
	if err != nil || stRes.IsError {
		t.Fatalf("git_status(path=portalite) failed: err=%v text=%s", err, firstTextContent(t, stRes))
	}
	if !strings.Contains(firstTextContent(t, stRes), "big.go") {
		t.Fatalf("git_status(portalite) missing modified big.go: %s", firstTextContent(t, stRes))
	}
	diffRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "show_diff",
		Arguments: map[string]any{"path": "portalite", "since": "git_head"},
	})
	if err != nil || diffRes.IsError {
		t.Fatalf("show_diff(path=portalite) failed: err=%v text=%s", err, firstTextContent(t, diffRes))
	}
	if !strings.Contains(firstTextContent(t, diffRes), "big.go") {
		t.Fatalf("show_diff(portalite) missing big.go: %s", firstTextContent(t, diffRes))
	}
	logRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_log",
		Arguments: map[string]any{"path": "portalite", "count": 5},
	})
	if err != nil || logRes.IsError {
		t.Fatalf("git_log(path=portalite) failed: err=%v text=%s", err, firstTextContent(t, logRes))
	}
	commitRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "git_commit",
		Arguments: map[string]any{
			"paths":   []string{"portalite/big.go"},
			"message": "test nested repo commit",
		},
	})
	if err != nil || commitRes.IsError {
		t.Fatalf("git_commit(paths=[portalite/big.go]) failed: err=%v text=%s", err, firstTextContent(t, commitRes))
	}
}

func TestLargeEditPreservesInlineLSPDiagnosticsAndNestedMultiRepoGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir() // Non-git parent directory (like work3/)

	subRepo := filepath.Join(wsDir, "portalite")
	if err := os.MkdirAll(subRepo, 0o755); err != nil {
		t.Fatalf("mkdir portalite: %v", err)
	}
	var bigGo strings.Builder
	bigGo.WriteString("package portalite\n\nfunc Baseline() int {\n\treturn 1\n}\n")
	initGitRepo(t, subRepo, map[string]string{
		"go.mod": "module example.com/portalite\n\ngo 1.24\n",
		"big.go": bigGo.String(),
	})

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.AllowWrite = true
	cfg.AllowShell = true

	rt, err := NewRuntime(ctx, RuntimeOptions{ConfigDir: cfgDir, Config: cfg})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()
	largePatch := buildLargeEditPatch(t, ctx, cs)
	checkLargeEditDiagnostics(t, ctx, cs, largePatch)
	checkNestedWorkspaceHints(t, ctx, cs)
	checkNestedRepoTools(t, ctx, cs)
}

func checkProjectDocFull(t *testing.T, ctx context.Context, cs *mcp.ClientSession, endMarker, secret string) {
	t.Helper()
	docRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_project_doc",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("get_project_doc failed: %v", err)
	}
	if docRes.IsError {
		t.Fatalf("get_project_doc returned tool error: %s", firstTextContent(t, docRes))
	}
	docText := firstTextContent(t, docRes)
	if !strings.Contains(docText, endMarker) {
		t.Fatalf("get_project_doc lost end marker (len=%d)", len(docText))
	}
	if strings.Contains(docText, "[raw: artifact://") || strings.Contains(docText, "[... output truncated") {
		t.Fatalf("get_project_doc was unexpectedly spilled or truncated")
	}
	if strings.Contains(docText, secret) {
		t.Fatalf("Secret Shield did not run on get_project_doc")
	}
}

func checkDocLoopWarning(t *testing.T, ctx context.Context, cs *mcp.ClientSession) {
	t.Helper()
	docRes2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_project_doc",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("second get_project_doc failed: %v", err)
	}
	docText2 := firstTextContent(t, docRes2)
	if !strings.Contains(docText2, "Loop warning") && !strings.Contains(strings.ToLower(docText2), "repeated") {
		t.Fatalf("expected LoopGuard warning on repeated get_project_doc")
	}
}

func checkAgentBriefFull(t *testing.T, ctx context.Context, cs *mcp.ClientSession, endMarker, secret string) {
	t.Helper()
	briefRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_agent_brief",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("get_agent_brief failed: %v", err)
	}
	if briefRes.IsError {
		t.Fatalf("get_agent_brief returned tool error: %s", firstTextContent(t, briefRes))
	}
	briefText := firstTextContent(t, briefRes)
	if !strings.Contains(briefText, "--- project-doc ---") {
		t.Fatalf("get_agent_brief missing Layer 5 project-doc section")
	}
	if !strings.Contains(briefText, endMarker) {
		t.Fatalf("get_agent_brief lost AGENTS.md end marker (len=%d)", len(briefText))
	}
	if strings.Contains(briefText, "[raw: artifact://") || strings.Contains(briefText, "[... output truncated") {
		t.Fatalf("get_agent_brief was unexpectedly spilled or truncated")
	}
	if strings.Contains(briefText, secret) {
		t.Fatalf("Secret Shield did not run on get_agent_brief")
	}
}

func checkLargeGoRange(t *testing.T, ctx context.Context, cs *mcp.ClientSession, marker string) {
	t.Helper()
	readLargeGo(t, ctx, cs, "large.go:1-250", marker, map[string]any{"path": "large.go:1-250"})
}

func checkLargeGoRaw(t *testing.T, ctx context.Context, cs *mcp.ClientSession, marker string) {
	t.Helper()
	readLargeGo(t, ctx, cs, "large.go:raw", marker, map[string]any{"path": "large.go:raw", "force": true})
}

func readLargeGo(t *testing.T, ctx context.Context, cs *mcp.ClientSession, path, marker string, args map[string]any) {
	t.Helper()
	readRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("read_file %s failed: %v", path, err)
	}
	if readRes.IsError {
		t.Fatalf("read_file %s returned error: %s", path, firstTextContent(t, readRes))
	}
	readText := firstTextContent(t, readRes)
	if !strings.Contains(readText, "package sample") || !strings.Contains(readText, marker) {
		t.Fatalf("read_file %s missing expected start/end lines", path)
	}
	if strings.Contains(readText, "[raw: artifact://") || strings.Contains(readText, "[... output truncated") {
		t.Fatalf("read_file %s was unexpectedly spilled or truncated", path)
	}
}

func TestSelfBudgetedToolsBypassStep7AndStep8Truncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	// Build a ~25 KiB / 300-line AGENTS.md with a unique marker at the end and a secret to verify Step 9 still runs.
	const (
		agentsEndMarker = "AGENTS_MD_FINAL_MARKER_987654321"
		agentsSecret    = "sk-ant-api03-abcdef0123456789abcdef0123456789abcdef0123456789"
	)
	var agentsBuilder strings.Builder
	agentsBuilder.WriteString("# Project Agent Rules\n")
	for i := 1; i <= 298; i++ {
		fmt.Fprintf(&agentsBuilder, "Rule %03d: %s\n", i, strings.Repeat("documentation-body-", 4))
	}
	agentsBuilder.WriteString("LeakCheck: " + agentsSecret + "\n")
	agentsBuilder.WriteString(agentsEndMarker + "\n")
	agentsContent := agentsBuilder.String()
	if len(agentsContent) <= artifact.InlineMaxBytes {
		t.Fatalf("AGENTS.md fixture (%d bytes) must exceed InlineMaxBytes (%d)", len(agentsContent), artifact.InlineMaxBytes)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte(agentsContent), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	// Build a 250-line Go file with unique start/end markers.
	const line250Marker = "LINE_250_END_MARKER_ABCDEF"
	var goBuilder strings.Builder
	goBuilder.WriteString("package sample\n")
	for i := 2; i <= 249; i++ {
		fmt.Fprintf(&goBuilder, "const val%03d = %d // %s\n", i, i, strings.Repeat("padding-", 8))
	}
	goBuilder.WriteString("const finalMarker = \"" + line250Marker + "\"\n")
	if err := os.WriteFile(filepath.Join(wsDir, "large.go"), []byte(goBuilder.String()), 0o644); err != nil {
		t.Fatalf("write large.go: %v", err)
	}

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.ShieldSecrets = true

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()
	checkProjectDocFull(t, ctx, cs, agentsEndMarker, agentsSecret)
	checkDocLoopWarning(t, ctx, cs)
	checkAgentBriefFull(t, ctx, cs, agentsEndMarker, agentsSecret)
	checkLargeGoRange(t, ctx, cs, line250Marker)
	checkLargeGoRaw(t, ctx, cs, line250Marker)
}

func TestExecCommandRequiresWorkspaceAfterLastDetach(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := config.Default()
	cfg.Roots = []string{t.TempDir()}
	rt, err := NewRuntime(ctx, RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()
	ws := rt.Workspace()
	if err := ws.DetachMount(ws.Mounts()[0].ID); err != nil {
		t.Fatal(err)
	}
	if rt.ActiveRoot() != "" || rt.ActiveRootFor("detached") != "" {
		t.Errorf("runtime still reports startup root: default=%q chat=%q", rt.ActiveRoot(), rt.ActiveRootFor("detached"))
	}
	res := callMCPTool(t, ctx, cs, "exec_command", map[string]any{"chat_id": "detached", "cmd": "echo unexpected"})
	if !res.IsError || !strings.Contains(strings.ToLower(firstTextContent(t, res)), "attach") {
		t.Fatalf("expected attach-first error, got %s", firstTextContent(t, res))
	}
}

func TestFrameToolsSaveInChatWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	defaultRoot, chatRoot := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(chatRoot, "source.txt"), []byte(strings.Repeat("sample text ", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Roots = []string{defaultRoot, chatRoot}
	cfg.SnapCompact.FrameSize = 768
	cfg.SnapCompact.MinTokens = 0
	rt, err := NewRuntime(ctx, RuntimeOptions{ConfigDir: t.TempDir(), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()
	const chatID = "frame-chat"
	if res := callMCPTool(t, ctx, cs, "set_project_root", map[string]any{"chat_id": chatID, "path": chatRoot}); res.IsError {
		t.Fatal(firstTextContent(t, res))
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"pack_to_frames", map[string]any{
			"chat_id": chatID,
			"mode":    "file_only",
			"sources": []map[string]string{{"kind": "file", "target": "source.txt"}},
		}},
		{"session_handoff", map[string]any{"chat_id": chatID, "goal": "frame fixture", "save_snap_frames": true}},
	} {
		res := callMCPTool(t, ctx, cs, tc.tool, tc.args)
		text := firstTextContent(t, res)
		if res.IsError {
			t.Fatalf("%s: %s", tc.tool, text)
		}
		frames, err := os.ReadDir(filepath.Join(chatRoot, ".webjjonku", "snap-frames"))
		if err != nil {
			t.Fatalf("%s: %v", tc.tool, err)
		}
		found := false
		for _, frame := range frames {
			if strings.HasSuffix(frame.Name(), ".png") && strings.Contains(text, frame.Name()) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s did not save its reported frame to the chat workspace: %s", tc.tool, text)
		}
	}
	if _, err := os.Stat(filepath.Join(defaultRoot, ".webjjonku", "snap-frames")); !os.IsNotExist(err) {
		t.Fatalf("chat frames reached the default workspace: %v", err)
	}
}

func checkExecArtifactSpill(t *testing.T, ctx context.Context, cs *mcp.ClientSession, artURIRegex *regexp.Regexp) {
	t.Helper()
	execRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "exec_command",
		Arguments: map[string]any{
			"cmd": "i=1; while [ $i -le 300 ]; do printf 'EXEC_LINE_%03d: %080d\\n' $i $i; i=$((i+1)); done",
		},
	})
	if err != nil {
		t.Fatalf("post-switch exec_command failed: %v", err)
	}
	if execRes.IsError {
		t.Fatalf("post-switch exec_command returned error: %s", firstTextContent(t, execRes))
	}
	execText := firstTextContent(t, execRes)
	execURI := artURIRegex.FindString(execText)
	if execURI == "" {
		t.Fatalf("expected exec_command output to spill to artifact://N, got: %s", execText[max(0, len(execText)-200):])
	}

	readExecArt, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": execURI + ":1-5"},
	})
	if err != nil {
		t.Fatalf("read_file(%s:1-5) failed: %v", execURI, err)
	}
	if readExecArt.IsError {
		t.Fatalf("read_file(%s:1-5) returned error: %s", execURI, firstTextContent(t, readExecArt))
	}
	readExecText := firstTextContent(t, readExecArt)
	if !strings.Contains(readExecText, "EXEC_LINE_001:") || !strings.Contains(readExecText, "EXEC_LINE_005:") {
		t.Fatalf("read_file(%s:1-5) missing expected spilled lines, got: %s", execURI, readExecText)
	}
}

func checkDiffArtifactSpill(t *testing.T, ctx context.Context, cs *mcp.ClientSession, wsDir2 string, artURIRegex *regexp.Regexp) {
	t.Helper()
	var diffBody strings.Builder
	diffBody.WriteString("initial line\n")
	for i := 1; i <= 350; i++ {
		fmt.Fprintf(&diffBody, "DIFF_ADDED_LINE_%03d: %s\n", i, strings.Repeat("delta-", 12))
	}
	if err := os.WriteFile(filepath.Join(wsDir2, "big.txt"), []byte(diffBody.String()), 0o644); err != nil {
		t.Fatalf("write wsDir2/big.txt: %v", err)
	}

	diffRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "show_diff",
		Arguments: map[string]any{
			"since":         "git_head",
			"include_patch": true,
		},
	})
	if err != nil {
		t.Fatalf("post-switch show_diff failed: %v", err)
	}
	if diffRes.IsError {
		t.Fatalf("post-switch show_diff returned error: %s", firstTextContent(t, diffRes))
	}
	diffText := firstTextContent(t, diffRes)
	diffURI := artURIRegex.FindString(diffText)
	if diffURI == "" {
		t.Fatalf("expected show_diff output to spill to artifact://M, got: %s", diffText[max(0, len(diffText)-200):])
	}

	readDiffArt, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": diffURI + ":1-5"},
	})
	if err != nil {
		t.Fatalf("read_file(%s:1-5) failed: %v", diffURI, err)
	}
	if readDiffArt.IsError {
		t.Fatalf("read_file(%s:1-5) returned error: %s", diffURI, firstTextContent(t, readDiffArt))
	}
	readDiffText := firstTextContent(t, readDiffArt)
	if !strings.Contains(readDiffText, "big.txt") {
		t.Fatalf("read_file(%s:1-5) missing expected diff header for big.txt, got: %s", diffURI, readDiffText)
	}
}

func TestWorkspaceSwitchSharedArtifactStoreRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir1 := t.TempDir()
	wsDir2 := t.TempDir()

	initGitRepo(t, wsDir2, map[string]string{
		"big.txt": "initial line\n",
	})

	cfg := config.Default()
	cfg.Roots = []string{wsDir1, wsDir2}
	cfg.ActiveRoot = wsDir1
	cfg.AllowShell = true
	cfg.AllowWrite = true

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	oldArtifacts := rt.Artifacts()
	oldSearch := rt.Search()

	// Switch workspace root from wsDir1 to wsDir2.
	switchRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_project_root",
		Arguments: map[string]any{"path": wsDir2},
	})
	if err != nil || switchRes.IsError {
		t.Fatalf("set_project_root failed: err=%v res=%v", err, switchRes)
	}
	if rt.Artifacts() != oldArtifacts {
		t.Fatalf("expected shared singleton ArtifactStore preserved after set_project_root")
	}
	if rt.Search() == oldSearch {
		t.Fatalf("expected SearchEngine rebuilt after set_project_root")
	}

	artURIRegex := regexp.MustCompile(`artifact://\d+`)

	checkExecArtifactSpill(t, ctx, cs, artURIRegex)

	checkDiffArtifactSpill(t, ctx, cs, wsDir2, artURIRegex)
}

func TestSessionHandoffPreservesFileOpsAndNextStepsWithoutSpill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	wsDir := t.TempDir()
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "file_a.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatalf("write file_a.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "file_b.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatalf("write file_b.go: %v", err)
	}

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
		Version:   "0.1.0",
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	// Record Read, Write, and RW operations.
	rt.Guard().RecordFileRead("file_a.go")
	rt.Guard().RecordFileWrite("file_a.go")
	rt.Guard().RecordFileRead("file_b.go")
	rt.Guard().RecordFileWrite("file_c.go")

	// Build a >20 KiB key_decisions block (exceeds 16 KiB Step 7 spill threshold).
	var decisions strings.Builder
	for i := 1; i <= 180; i++ {
		fmt.Fprintf(&decisions, "- Decision %03d: Preserve stateless HTTP isolation, kernel confinement, and UTF-8 safety for component_%03d.\n", i, i)
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "session_handoff",
		Arguments: map[string]any{
			"goal":          "Verify large session_handoff keeps File Operations and Next Steps",
			"constraints":   "No Step 7 spill truncation",
			"key_decisions": decisions.String(),
			"next_steps":    "Run full Tier 1-4 E2E verification suite",
		},
	})
	if err != nil {
		t.Fatalf("session_handoff RPC error: %v", err)
	}
	if res.IsError {
		t.Fatalf("session_handoff returned error: %s", firstTextContent(t, res))
	}

	out := firstTextContent(t, res)
	if strings.Contains(out, "[raw: artifact://") {
		t.Fatalf("session_handoff must NOT be head-truncated by Step 7 artifact spill:\n%s", out[max(0, len(out)-300):])
	}
	for _, want := range []string{
		"file_a.go (RW)",
		"file_b.go (Read)",
		"file_c.go (Write)",
		"## Next Steps",
		"Run full Tier 1-4 E2E verification suite",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("session_handoff output missing %q", want)
		}
	}

	// Also verify >36 KiB handoff (exceeds Step 8 32 KiB middle-elision budget) STILL preserves tail FileOps and Next Steps.
	var hugeDecisions strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&hugeDecisions, "- HugeDecision %03d: Preserve stateless HTTP isolation, kernel confinement, and UTF-8 safety for module_%03d.\n", i, i)
	}
	resHuge, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "session_handoff",
		Arguments: map[string]any{
			"goal":          "Verify huge handoff middle-elision keeps tail sections",
			"key_decisions": hugeDecisions.String(),
			"next_steps":    "Tail step must survive middle elision",
		},
	})
	if err != nil || resHuge.IsError {
		t.Fatalf("huge session_handoff failed: err=%v res=%v", err, resHuge)
	}
	hugeOut := firstTextContent(t, resHuge)
	for _, want := range []string{
		"file_a.go (RW)",
		"## Next Steps",
		"Tail step must survive middle elision",
	} {
		if !strings.Contains(hugeOut, want) {
			t.Errorf("huge session_handoff middle-elision dropped %q", want)
		}
	}
}
