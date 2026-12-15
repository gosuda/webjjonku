package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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
		for _, event := range slices.Backward(events) {
			if event.Tool == toolName {
				return event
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
	} else if len(batchEv.Entries[1].Children[0].Snippet) == 0 {
		t.Errorf("batch_read grep child expected matched line snippets, got %+v", batchEv.Entries[1].Children[0])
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
		{"clock_curr_time", map[string]any{"chat_id": "c_logtest1234"}},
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
	if ct := lastEvent("clock_curr_time"); ct.ChatID != "c_logtest1234" {
		t.Errorf("clock_curr_time expected ChatID=%q, got %q", "c_logtest1234", ct.ChatID)
	}

	// 7. Multi-file edit sets TargetExtra (+1 files) and does NOT false-mask Go code variable assignments in live diffs.
	alphaRead, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "alpha.go"},
	})
	if err != nil || alphaRead.IsError {
		t.Fatalf("read_file alpha.go failed: %v", err)
	}
	betaRead, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "beta.go"},
	})
	if err != nil || betaRead.IsError {
		t.Fatalf("read_file beta.go failed: %v", err)
	}
	extractTag := func(res *mcp.CallToolResult) string {
		txt := res.Content[0].(*mcp.TextContent).Text
		i := strings.IndexByte(txt, '#')
		return txt[i+1 : i+5]
	}
	multiPatch := "[alpha.go#" + extractTag(alphaRead) + "]\nPUT 3*:\n+func AlphaTarget(envTok string) string {\n+\ttoken := envTok\n+\treturn token\n+}\n\n" +
		"[beta.go#" + extractTag(betaRead) + "]\nPUT 3*:\n+func BetaTarget(initialToken string) string {\n+\tvar token string\n+\ttoken = initialToken\n+\treturn AlphaTarget(token)\n+}\n"
	editRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": multiPatch},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("multi-file edit failed: err=%v res=%v", err, editRes)
	}
	editEv := lastEvent("edit")
	if editEv.Count != 2 || editEv.TargetExtra != "+1 files" {
		t.Fatalf("expected multi-file edit TargetExtra=+1 files and Count=2, got count=%d extra=%q", editEv.Count, editEv.TargetExtra)
	}
	var diffLines []string
	for _, fd := range editEv.Diffs {
		for _, h := range fd.Hunks {
			for _, ln := range h.Lines {
				diffLines = append(diffLines, ln.Text)
			}
		}
	}
	joinedDiff := strings.Join(diffLines, "\n")
	if strings.Contains(joinedDiff, "{{secret:") || !strings.Contains(joinedDiff, "token = initialToken") {
		t.Fatalf("Go variable assignment was over-masked in live diff:\n%s", joinedDiff)
	}
}

func checkProjectListResponse(t *testing.T, res *mcp.CallToolResult, root string) {
	t.Helper()
	text := firstTextContent(t, res)
	if res.IsError || res.StructuredContent != nil || !strings.Contains(text, "1 shown of 2") || strings.Contains(text, filepath.Join(root, "omega")) {
		t.Fatalf("unexpected filtered response: %s", text)
	}
}

func checkActiveProjectRow(t *testing.T, list ToolLiveEvent, root, secret string) {
	t.Helper()
	if list.Count != 1 || list.Pattern != "uniqueneedle" || len(list.Entries) != 1 || list.Entries[0].Badge != "active" ||
		!strings.Contains(list.Entries[0].Label, filepath.Join(root, "alpha")) || strings.Contains(list.Entries[0].Label, secret) ||
		utf8.RuneCountInString(list.Entries[0].Label) != 160 || len(list.Meta) != 1 || list.Meta[0] != (LiveKV{Key: "truncated", Value: "true"}) {
		t.Errorf("live projects do not match the selected, limited rows: %+v", list)
	}
}

func projectEventFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secret := "ghp_" + strings.Repeat("Z9y8", 9)
	pkg := `{"description":"UniqueNeedle ` + secret + `\n* not another project ` + strings.Repeat("x", 200) + `"}`
	for _, name := range []string{"alpha", "omega"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inner := filepath.Join(root, "alpha", "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	return root, inner, secret
}

func TestProjectLiveEventsMatchChatSelection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root, inner, secret := projectEventFixture(t)

	cfg := config.Default()
	cfg.Roots = []string{root}
	cfg.ActiveRoot = root
	cfg.ShieldSecrets = true
	var mu sync.Mutex
	var event ToolLiveEvent
	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: t.TempDir(),
		Config:    cfg,
		OnSSEEvent: func(kind string, payload any) {
			if kind == "tool_live" {
				mu.Lock()
				event = payload.(ToolLiveEvent)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	defer cleanup()

	const chatID = "c_projecttest1"
	call := func(name string, args map[string]any) (*mcp.CallToolResult, ToolLiveEvent) {
		t.Helper()
		args["chat_id"] = chatID
		res := callMCPTool(t, ctx, cs, name, args)
		mu.Lock()
		defer mu.Unlock()
		if event.Tool != name || event.ChatID != chatID {
			t.Fatalf("unexpected live event for %s: %+v", name, event)
		}
		return res, event
	}

	if res, _ := call("set_project_root", map[string]any{"path": "alpha"}); res.IsError {
		t.Fatal(firstTextContent(t, res))
	}
	res, list := call("list_projects", map[string]any{"query": " uniqueneedle ", "limit": 1})
	checkProjectListResponse(t, res, root)
	checkActiveProjectRow(t, list, root, secret)

	res, switched := call("set_project_root", map[string]any{"path": "inner"})
	if res.IsError || res.StructuredContent != nil || !strings.Contains(firstTextContent(t, res), inner) ||
		switched.TargetPath != inner || len(switched.Entries) != 1 || switched.Entries[0].Path != inner {
		t.Errorf("relative switch did not display the selected root %q: %+v", inner, switched)
	}
	res, missing := call("read_file", map[string]any{"path": "missing.txt:2-4"})
	if !res.IsError || missing.TargetPath != filepath.Join(inner, "missing.txt") || missing.TargetExtra != ":2-4" {
		t.Errorf("error target was not resolved in the selected chat: %+v", missing)
	}
}

func TestToolLiveEventsAllDetailedToolsAndErrorCards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfgDir := t.TempDir()
	wsDir := t.TempDir()

	initGitRepo(t, wsDir, map[string]string{
		"main.go":   "package main\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n",
		"AGENTS.md": "# Project Rules\n\nAlways verify before finishing.\n",
	})
	nestedDir := filepath.Join(wsDir, "subrepo")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, nestedDir, map[string]string{
		"README.md": "# Subrepo Demo\n",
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
		for _, event := range slices.Backward(events) {
			if event.Tool == toolName {
				return event
			}
		}
		t.Fatalf("no tool_live event captured for %q", toolName)
		return ToolLiveEvent{}
	}
	hasMeta := func(ev ToolLiveEvent, k, v string) bool {
		for _, kv := range ev.Meta {
			if kv.Key == k && (v == "" || kv.Value == v) {
				return true
			}
		}
		return false
	}

	// 1. git_status on a clean repo emits a green "clean" entry (not empty).
	// Note: nested subrepo appears as untracked unless ignored; check subrepo itself which is clean.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_status",
		Arguments: map[string]any{"path": "subrepo"},
	}); err != nil || res.IsError {
		t.Fatalf("git_status subrepo failed: err=%v res=%v", err, res)
	}
	gsClean := lastEvent("git_status")
	if !hasMeta(gsClean, "clean", "true") || len(gsClean.Entries) != 1 || gsClean.Entries[0].Badge != "clean" {
		t.Errorf("clean git_status expected clean meta + entry, got meta=%+v entries=%+v", gsClean.Meta, gsClean.Entries)
	}

	// 2. write_file new & overwrite emit mode/lines/bytes meta.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "write_file",
		Arguments: map[string]any{"path": "notes.txt", "content": "alpha\nbeta\n"},
	}); err != nil || res.IsError {
		t.Fatalf("write_file new failed: err=%v res=%v", err, res)
	}
	wfNew := lastEvent("write_file")
	if !hasMeta(wfNew, "mode", "new") || !hasMeta(wfNew, "lines", "2") || !hasMeta(wfNew, "bytes", "") {
		t.Errorf("write_file new missing expected meta: %+v", wfNew.Meta)
	}
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "write_file",
		Arguments: map[string]any{"path": "notes.txt", "content": "alpha\nbeta\ngamma\n"},
	}); err != nil || res.IsError {
		t.Fatalf("write_file overwrite failed: err=%v res=%v", err, res)
	}
	wfOver := lastEvent("write_file")
	if !hasMeta(wfOver, "mode", "overwrite") || !hasMeta(wfOver, "lines", "3") {
		t.Errorf("write_file overwrite missing expected meta: %+v", wfOver.Meta)
	}

	// 3. git_commit emits stage_all meta, commit hash, and git output lines.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_commit",
		Arguments: map[string]any{"message": "add notes", "paths": []string{"notes.txt"}},
	}); err != nil || res.IsError {
		t.Fatalf("git_commit failed: err=%v res=%v", err, res)
	}
	gcEv := lastEvent("git_commit")
	if !hasMeta(gcEv, "commit", "") || len(gcEv.Entries) < 2 {
		t.Errorf("git_commit expected commit meta and file+git entries, got meta=%+v entries=%+v", gcEv.Meta, gcEv.Entries)
	}
	sawFileBadge, sawGitBadge := false, false
	for _, ent := range gcEv.Entries {
		if ent.Badge == "file" {
			sawFileBadge = true
		}
		if ent.Badge == "git" {
			sawGitBadge = true
		}
	}
	if !sawFileBadge || !sawGitBadge {
		t.Errorf("git_commit expected both file and git entries, got %+v", gcEv.Entries)
	}

	// 4. exec_command with long / multi-line command prepends full "$ ..." lines + "---" inside Body.
	longCmd := "echo line_one_marker\necho line_two_marker_" + strings.Repeat("x", 110)
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "exec_command",
		Arguments: map[string]any{"cmd": longCmd},
	}); err != nil || res.IsError {
		t.Fatalf("exec_command long failed: err=%v res=%v", err, res)
	}
	execEv := lastEvent("exec_command")
	if execEv.Body == nil || len(execEv.Body.Lines) < 4 {
		t.Fatalf("exec_command long expected full command + divider + output in body, got %+v", execEv.Body)
	}
	if !strings.HasPrefix(execEv.Body.Lines[0], "$ echo line_one_marker") || execEv.Body.Lines[2] != "---" {
		t.Errorf("exec_command long body missing $ command header / divider: %+v", execEv.Body.Lines)
	}

	// 5. list_projects includes nested git repo and respects empty query without falling back to mounts.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_projects",
		Arguments: map[string]any{},
	}); err != nil || res.IsError {
		t.Fatalf("list_projects failed: err=%v res=%v", err, res)
	}
	lpEv := lastEvent("list_projects")
	if lpEv.Count < 2 || len(lpEv.Entries) < 2 {
		t.Errorf("list_projects expected root + nested subrepo, got count=%d entries=%+v", lpEv.Count, lpEv.Entries)
	}
	foundSub := false
	for _, ent := range lpEv.Entries {
		if strings.Contains(ent.Label, "subrepo") {
			foundSub = true
		}
	}
	if !foundSub {
		t.Errorf("list_projects entries missing nested subrepo: %+v", lpEv.Entries)
	}

	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_projects",
		Arguments: map[string]any{"query": "definitely_no_such_repo_xyz"},
	}); err != nil || res.IsError {
		t.Fatalf("list_projects empty query failed: err=%v res=%v", err, res)
	}
	lpEmpty := lastEvent("list_projects")
	if lpEmpty.Count != 0 || lpEmpty.Pattern != "definitely_no_such_repo_xyz" || len(lpEmpty.Entries) != 1 || lpEmpty.Entries[0].Label != "(no matching projects found)" {
		t.Errorf("list_projects empty query unexpected event: count=%d pattern=%q entries=%+v", lpEmpty.Count, lpEmpty.Pattern, lpEmpty.Entries)
	}

	// 6. get_project_doc extracts AGENTS.md into source meta and Body.Title.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_project_doc",
		Arguments: map[string]any{},
	}); err != nil || res.IsError {
		t.Fatalf("get_project_doc failed: err=%v res=%v", err, res)
	}
	docEv := lastEvent("get_project_doc")
	if !hasMeta(docEv, "source", "AGENTS.md") || docEv.Body == nil || docEv.Body.Title != "project_doc: AGENTS.md" {
		t.Errorf("get_project_doc expected source=AGENTS.md and title, got meta=%+v body=%+v", docEv.Meta, docEv.Body)
	}

	// 7. set_project_root emits a green root entry.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_project_root",
		Arguments: map[string]any{"path": wsDir},
	}); err != nil || res.IsError {
		t.Fatalf("set_project_root failed: err=%v res=%v", err, res)
	}
	sprEv := lastEvent("set_project_root")
	if len(sprEv.Entries) != 1 || sprEv.Entries[0].Badge != "root" {
		t.Errorf("set_project_root expected root entry, got %+v", sprEv.Entries)
	}

	// 8. remember (multi-line -> Body), update_memory_note (single-line -> update entry), forget_memory_note (del entry).
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "remember",
		Arguments: map[string]any{"key": "arch", "value": "line one\nline two\nline three"},
	}); err != nil || res.IsError {
		t.Fatalf("remember failed: err=%v res=%v", err, res)
	}
	remEv := lastEvent("remember")
	if remEv.Body == nil || remEv.Body.Kind != "text" || len(remEv.Body.Lines) != 3 {
		t.Errorf("multi-line remember expected boxed body with 3 lines, got %+v", remEv.Body)
	}
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "update_memory_note",
		Arguments: map[string]any{"key": "arch", "value": "single line summary"},
	}); err != nil || res.IsError {
		t.Fatalf("update_memory_note failed: err=%v res=%v", err, res)
	}
	updEv := lastEvent("update_memory_note")
	if len(updEv.Entries) != 1 || updEv.Entries[0].Badge != "update" {
		t.Errorf("single-line update_memory_note expected update entry, got %+v", updEv.Entries)
	}
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "forget_memory_note",
		Arguments: map[string]any{"key": "arch"},
	}); err != nil || res.IsError {
		t.Fatalf("forget_memory_note failed: err=%v res=%v", err, res)
	}
	delEv := lastEvent("forget_memory_note")
	if len(delEv.Entries) != 1 || delEv.Entries[0].Badge != "del" || delEv.Entries[0].Label != "arch" {
		t.Errorf("forget_memory_note expected del entry, got %+v", delEv.Entries)
	}

	// 9. update_plan with explanation emits note badge at index 0.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "update_plan",
		Arguments: map[string]any{
			"explanation": "Re-scoped after reviewing nested repo",
			"plan": []map[string]any{
				{"step": "Verify tests", "status": "in_progress"},
			},
		},
	}); err != nil || res.IsError {
		t.Fatalf("update_plan with explanation failed: err=%v res=%v", err, res)
	}
	upEv := lastEvent("update_plan")
	if len(upEv.Entries) != 2 || upEv.Entries[0].Badge != "note" || upEv.Entries[1].Badge != "[>]" {
		t.Errorf("update_plan with explanation expected note + step entries, got %+v", upEv.Entries)
	}

	// 10. clock_curr_time emits time entries alongside value meta.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "clock_curr_time",
		Arguments: map[string]any{},
	}); err != nil || res.IsError {
		t.Fatalf("clock_curr_time failed: err=%v res=%v", err, res)
	}
	clkEv := lastEvent("clock_curr_time")
	if !hasMeta(clkEv, "value", "") || len(clkEv.Entries) < 2 || clkEv.Entries[0].Badge != "time" {
		t.Errorf("clock_curr_time expected value meta and time entries, got meta=%+v entries=%+v", clkEv.Meta, clkEv.Entries)
	}

	// 11. skills_read captures skill name and line count.
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "skills_read",
		Arguments: map[string]any{"name": "hashline-edit-verify"},
	}); err != nil || res.IsError {
		t.Fatalf("skills_read failed: err=%v res=%v", err, res)
	}
	skEv := lastEvent("skills_read")
	if skEv.Body == nil || skEv.Body.Title != "skill: hashline-edit-verify" || len(skEv.Body.Lines) == 0 {
		t.Errorf("skills_read expected titled body, got %+v", skEv.Body)
	}

	// 12a. edit tag mismatch emits universal detailed error card with resolved TargetPath.
	mismatchRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": "[main.go#DEAD]\nPUT 3:\n+func Hello() string {\n"},
	})
	if err != nil || !mismatchRes.IsError {
		t.Fatalf("expected edit tag mismatch error, got err=%v res=%+v", err, mismatchRes)
	}
	errEv := lastEvent("edit")
	if errEv.Status != "error" || !strings.HasSuffix(errEv.TargetPath, "main.go") {
		t.Errorf("failed edit expected status=error and TargetPath ending in main.go, got status=%q target=%q", errEv.Status, errEv.TargetPath)
	}
	if errEv.Body == nil || errEv.Body.Kind != "error" || errEv.Body.Badge != "error" {
		t.Fatalf("failed edit expected universal detailed error card, got %+v", errEv.Body)
	}
	if !strings.Contains(strings.Join(errEv.Body.Lines, "\n"), "tag mismatch") {
		t.Errorf("failed edit error card missing tag mismatch explanation:\n%s", strings.Join(errEv.Body.Lines, "\n"))
	}

	// 12b. Syntax-breaking edit still writes (non-blocking) and emits a yellow BOUNDARY WARNING entry.
	readRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "main.go"},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file main.go failed: %v", err)
	}
	txt := readRes.Content[0].(*mcp.TextContent).Text
	i := strings.IndexByte(txt, '#')
	tag := txt[i+1 : i+5]
	brokenPatch := "[main.go#" + tag + "]\nPUT 3.=5:\n+func Hello() string {\n+\treturn \"broken\"\n"
	editWarnRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": brokenPatch},
	})
	if err != nil || editWarnRes.IsError {
		t.Fatalf("expected non-blocking syntax edit to succeed with warning, got err=%v res=%+v", err, editWarnRes)
	}
	warnEv := lastEvent("edit")
	sawBoundaryWarn := false
	for _, ent := range warnEv.Entries {
		if ent.Badge == "warn" && strings.Contains(ent.Label, "BOUNDARY WARNING") {
			sawBoundaryWarn = true
		}
	}
	if !sawBoundaryWarn {
		t.Errorf("expected yellow BOUNDARY WARNING live entry on syntax-breaking edit, got entries=%+v", warnEv.Entries)
	}

	// 13. Nested repo passed to workspace emits detailed error card with Hint.
	hintRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "git_status",
		Arguments: map[string]any{"workspace": "subrepo"},
	})
	if err != nil || !hintRes.IsError {
		t.Fatalf("expected git_status workspace error, got err=%v res=%+v", err, hintRes)
	}
	hintEv := lastEvent("git_status")
	if hintEv.Body == nil || hintEv.Body.Kind != "error" {
		t.Fatalf("expected detailed error card for nested repo hint, got %+v", hintEv.Body)
	}
	if !strings.Contains(strings.Join(hintEv.Body.Lines, "\n"), "path=") {
		t.Errorf("nested repo hint error card missing path= suggestion: %+v", hintEv.Body.Lines)
	}
}
