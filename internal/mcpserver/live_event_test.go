package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
)

func TestToolLiveEventsCaptureFilesContentAndMaskSecrets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	ghSecret := "ghp_" + strings.Repeat("Z9y8", 9)
	initGitRepo(t, wsDir, map[string]string{
		"alpha.go": "package demo\n\nfunc AlphaTarget() string {\n\treturn \"hello\"\n}\n",
		"beta.go":  "package demo\n\nfunc BetaTarget() string {\n\treturn AlphaTarget()\n}\n",
		"env.txt":  "GITHUB_TOKEN=" + ghSecret + "\nSAFE_LINE=ok\n",
	})

	var mu sync.Mutex
	var events []ToolLiveEvent

	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.AllowWrite = true
	cfg.AllowShell = true
	cfg.ShieldSecrets = true

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
		OnSSEEvent: func(eventType string, payload any) {
			if eventType != "tool_live" {
				return
			}
			if tl, ok := payload.(ToolLiveEvent); ok {
				mu.Lock()
				events = append(events, tl)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	lastEvent := func(toolName string) ToolLiveEvent {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Tool == toolName {
				return events[i]
			}
		}
		t.Fatalf("no tool_live event captured for %q", toolName)
		return ToolLiveEvent{}
	}

	// 1. read_file captures file body AND masks raw secrets before emitting live event.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "env.txt"},
	}); err != nil || res.IsError {
		t.Fatalf("read_file failed: err=%v res=%v", err, res)
	}
	readEv := lastEvent("read_file")
	if readEv.Body == nil || readEv.Body.Kind != "code" || len(readEv.Body.Lines) < 2 {
		t.Fatalf("read_file missing code body: %+v", readEv.Body)
	}
	joinedRead := strings.Join(readEv.Body.Lines, "\n")
	if strings.Contains(joinedRead, ghSecret) {
		t.Fatalf("read_file live event leaked raw secret: %s", joinedRead)
	}
	if !strings.Contains(joinedRead, "SAFE_LINE=ok") {
		t.Fatalf("read_file live event missing content: %s", joinedRead)
	}

	// 2. grep captures options, match/file counts, and full matched file list + match lines.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "grep",
		Arguments: map[string]any{
			"pattern":      "AlphaTarget",
			"include_glob": "*.go",
			"ignore_case":  true,
		},
	}); err != nil || res.IsError {
		t.Fatalf("grep failed: err=%v res=%v", err, res)
	}
	grepEv := lastEvent("grep")
	if grepEv.Pattern != "AlphaTarget" || len(grepEv.Entries) != 2 {
		t.Fatalf("grep live event expected 2 matched files, got pattern=%q entries=%+v", grepEv.Pattern, grepEv.Entries)
	}
	foundOpts := false
	for _, kv := range grepEv.Meta {
		if kv.Key == "opts" && strings.Contains(kv.Value, "glob=*.go") && strings.Contains(kv.Value, "-i") {
			foundOpts = true
		}
	}
	if !foundOpts {
		t.Fatalf("grep live event missing opts meta: %+v", grepEv.Meta)
	}
	if len(grepEv.Entries[0].Snippet) == 0 {
		t.Fatalf("grep live event missing matched line snippets: %+v", grepEv.Entries)
	}

	// 3. glob captures full matched file list.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "glob",
		Arguments: map[string]any{"pattern": "*.go"},
	}); err != nil || res.IsError {
		t.Fatalf("glob failed: err=%v res=%v", err, res)
	}
	globEv := lastEvent("glob")
	if len(globEv.Entries) != 2 {
		t.Fatalf("glob live event expected 2 matched files, got %+v", globEv.Entries)
	}

	// 4. batch_read captures every sub-request and nested matched file lists for grep/glob.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"requests": []map[string]any{
				{"kind": "read", "path": "alpha.go"},
				{"kind": "grep", "pattern": "AlphaTarget", "include_glob": "*.go"},
				{"kind": "glob", "pattern": "*.go"},
			},
		},
	}); err != nil || res.IsError {
		t.Fatalf("batch_read failed: err=%v res=%v", err, res)
	}
	batchEv := lastEvent("batch_read")
	if len(batchEv.Entries) != 3 {
		t.Fatalf("batch_read live event expected 3 entries, got %+v", batchEv.Entries)
	}
	if len(batchEv.Entries[0].Snippet) == 0 {
		t.Errorf("batch_read read item missing preview snippet: %+v", batchEv.Entries[0])
	}
	if len(batchEv.Entries[1].Children) != 2 {
		t.Errorf("batch_read grep item expected 2 child files, got %+v", batchEv.Entries[1].Children)
	}
	if len(batchEv.Entries[2].Children) != 2 {
		t.Errorf("batch_read glob item expected 2 child files, got %+v", batchEv.Entries[2].Children)
	}

	// 5. exec_command captures exit code and masked stdout body.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "exec_command",
		Arguments: map[string]any{"cmd": "printf 'exec_ok_line\\nTOKEN=" + ghSecret + "\\n'"},
	}); err != nil || res.IsError {
		t.Fatalf("exec_command failed: err=%v res=%v", err, res)
	}
	execEv := lastEvent("exec_command")
	if execEv.Body == nil || execEv.Body.Kind != "exec" {
		t.Fatalf("exec_command missing exec body: %+v", execEv.Body)
	}
	execText := strings.Join(execEv.Body.Lines, "\n")
	if !strings.Contains(execText, "exec_ok_line") {
		t.Fatalf("exec_command live body missing stdout: %s", execText)
	}
	if strings.Contains(execText, ghSecret) {
		t.Fatalf("exec_command live body leaked raw secret: %s", execText)
	}

	// 6. list_directory, tree, git_status, update_plan, clock_curr_time emit rich metadata.
	if err := os.WriteFile(filepath.Join(wsDir, "untracked.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"list_directory", map[string]any{}},
		{"tree", map[string]any{"depth": 2}},
		{"git_status", map[string]any{}},
		{"update_plan", map[string]any{
			"plan": []map[string]any{
				{"step": "first", "status": "completed"},
				{"step": "second", "status": "in_progress"},
			},
		}},
		{"clock_curr_time", map[string]any{}},
	} {
		if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.args}); err != nil || res.IsError {
			t.Fatalf("%s failed: err=%v res=%v", call.name, err, res)
		}
	}

	if ld := lastEvent("list_directory"); len(ld.Entries) < 3 {
		t.Errorf("list_directory expected >=3 entries, got %+v", ld.Entries)
	}
	if tr := lastEvent("tree"); tr.Body == nil || tr.Body.Kind != "tree" || len(tr.Body.Lines) == 0 {
		t.Errorf("tree expected boxed tree body, got %+v", tr.Body)
	}
	if gs := lastEvent("git_status"); len(gs.Entries) == 0 {
		t.Errorf("git_status expected untracked file entry, got %+v", gs)
	}
	if up := lastEvent("update_plan"); len(up.Entries) != 2 || up.Entries[0].Badge != "[x]" || up.Entries[1].Badge != "[>]" {
		t.Errorf("update_plan unexpected entries: %+v", up.Entries)
	}
	if ct := lastEvent("clock_curr_time"); len(ct.Meta) == 0 || ct.Meta[0].Key != "value" {
		t.Errorf("clock_curr_time missing value meta: %+v", ct.Meta)
	}
}
