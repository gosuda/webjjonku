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

type liveCapture struct {
	mu     sync.Mutex
	events []ToolLiveEvent
	ctx    context.Context
	cs     *mcp.ClientSession
}

func newLiveCapture(t *testing.T, wsDir string) (*Runtime, *liveCapture, func()) {
	t.Helper()
	lc := &liveCapture{ctx: context.Background()}
	cfg := config.Default()
	cfg.Roots = []string{wsDir}
	cfg.ActiveRoot = wsDir
	cfg.AllowWrite = true
	cfg.AllowShell = true
	cfg.ShieldSecrets = true
	rt, err := NewRuntime(lc.ctx, RuntimeOptions{
		ConfigDir: t.TempDir(),
		Config:    cfg,
		OnSSEEvent: func(eventType string, payload any) {
			if eventType != "tool_live" {
				return
			}
			if tl, ok := payload.(ToolLiveEvent); ok {
				lc.mu.Lock()
				lc.events = append(lc.events, tl)
				lc.mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	cs, cleanup := connectInMemoryClient(t, lc.ctx, rt.Server())
	lc.cs = cs
	return rt, lc, cleanup
}

func (lc *liveCapture) last(t *testing.T, toolName string) ToolLiveEvent {
	t.Helper()
	lc.mu.Lock()
	defer lc.mu.Unlock()
	for _, event := range slices.Backward(lc.events) {
		if event.Tool == toolName {
			return event
		}
	}
	t.Fatalf("no tool_live event captured for %q", toolName)
	return ToolLiveEvent{}
}

func (lc *liveCapture) call(t *testing.T, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s failed: err=%v res=%v", name, err, res)
	}
	return res
}

func liveHasMeta(ev ToolLiveEvent, key, value string) bool {
	for _, kv := range ev.Meta {
		if kv.Key == key && (value == "" || kv.Value == value) {
			return true
		}
	}
	return false
}

func liveMetaHas(ev ToolLiveEvent, key string, subs ...string) bool {
	for _, kv := range ev.Meta {
		if kv.Key != key {
			continue
		}
		ok := true
		for _, sub := range subs {
			if !strings.Contains(kv.Value, sub) {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func liveTag(res *mcp.CallToolResult) string {
	txt := res.Content[0].(*mcp.TextContent).Text
	i := strings.IndexByte(txt, '#')
	return txt[i+1 : i+5]
}

func checkLiveReadSecret(t *testing.T, lc *liveCapture, secret string) {
	t.Helper()
	// 1. read_file captures file body AND masks raw secrets before emitting live event.
	lc.call(t, "read_file", map[string]any{"path": "env.txt"})
	readEv := lc.last(t, "read_file")
	if readEv.Body == nil || readEv.Body.Kind != "code" || len(readEv.Body.Lines) < 2 {
		t.Fatalf("read_file missing code body: %+v", readEv.Body)
	}
	joinedRead := strings.Join(readEv.Body.Lines, "\n")
	if strings.Contains(joinedRead, secret) {
		t.Fatalf("read_file live event leaked raw secret: %s", joinedRead)
	}
	if !strings.Contains(joinedRead, "SAFE_LINE=ok") {
		t.Fatalf("read_file live event missing content: %s", joinedRead)
	}
}

func checkLiveGrep(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 2. grep captures options, match/file counts, and full matched file list + match lines.
	lc.call(t, "grep", map[string]any{
		"pattern":      "AlphaTarget",
		"include_glob": "*.go",
		"ignore_case":  true,
	})
	grepEv := lc.last(t, "grep")
	if grepEv.Pattern != "AlphaTarget" || len(grepEv.Entries) != 2 {
		t.Fatalf("grep live event expected 2 matched files, got pattern=%q entries=%+v", grepEv.Pattern, grepEv.Entries)
	}
	if !liveMetaHas(grepEv, "opts", "-i", "glob=*.go") {
		t.Fatalf("grep live event missing opts meta: %+v", grepEv.Meta)
	}
	if len(grepEv.Entries[0].Snippet) == 0 {
		t.Fatalf("grep live event missing matched line snippets: %+v", grepEv.Entries)
	}
}

func checkLiveGlob(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 3. glob captures full matched file list.
	lc.call(t, "glob", map[string]any{"pattern": "*.go"})
	globEv := lc.last(t, "glob")
	if len(globEv.Entries) != 2 {
		t.Fatalf("glob live event expected 2 matched files, got %+v", globEv.Entries)
	}
}

func checkLiveBatch(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 4. batch_read captures every sub-request and nested matched file lists for grep/glob.
	lc.call(t, "batch_read", map[string]any{
		"requests": []map[string]any{
			{"kind": "read", "path": "alpha.go"},
			{"kind": "grep", "pattern": "AlphaTarget", "include_glob": "*.go"},
			{"kind": "glob", "pattern": "*.go"},
		},
	})
	batchEv := lc.last(t, "batch_read")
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
}

func checkLiveExecSecret(t *testing.T, lc *liveCapture, secret string) {
	t.Helper()
	// 5. exec_command captures exit code and masked stdout body.
	lc.call(t, "exec_command", map[string]any{"cmd": "printf 'exec_ok_line\\nTOKEN=" + secret + "\\n'"})
	execEv := lc.last(t, "exec_command")
	if execEv.Body == nil || execEv.Body.Kind != "exec" {
		t.Fatalf("exec_command missing exec body: %+v", execEv.Body)
	}
	execText := strings.Join(execEv.Body.Lines, "\n")
	if !strings.Contains(execText, "exec_ok_line") {
		t.Fatalf("exec_command live body missing stdout: %s", execText)
	}
	if strings.Contains(execText, secret) {
		t.Fatalf("exec_command live body leaked raw secret: %s", execText)
	}
}

func callLiveMisc(t *testing.T, lc *liveCapture, wsDir string) {
	t.Helper()
	// 6. list_directory, tree, git_status, update_plan, clock_curr_time emit rich metadata.
	if err := os.WriteFile(filepath.Join(wsDir, "untracked.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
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
		lc.call(t, tc.name, tc.args)
	}
}

func checkLiveMisc(t *testing.T, lc *liveCapture) {
	t.Helper()
	if ld := lc.last(t, "list_directory"); len(ld.Entries) < 3 {
		t.Errorf("list_directory expected >=3 entries, got %+v", ld.Entries)
	}
	if tr := lc.last(t, "tree"); tr.Body == nil || tr.Body.Kind != "tree" || len(tr.Body.Lines) == 0 {
		t.Errorf("tree expected boxed tree body, got %+v", tr.Body)
	}
	if gs := lc.last(t, "git_status"); len(gs.Entries) == 0 {
		t.Errorf("git_status expected untracked file entry, got %+v", gs)
	}
	if up := lc.last(t, "update_plan"); len(up.Entries) != 2 || up.Entries[0].Badge != "[x]" || up.Entries[1].Badge != "[>]" {
		t.Errorf("update_plan unexpected entries: %+v", up.Entries)
	}
	if ct := lc.last(t, "clock_curr_time"); len(ct.Meta) == 0 || ct.Meta[0].Key != "value" {
		t.Errorf("clock_curr_time missing value meta: %+v", ct.Meta)
	}
	if ct := lc.last(t, "clock_curr_time"); ct.ChatID != "c_logtest1234" {
		t.Errorf("clock_curr_time expected ChatID=%q, got %q", "c_logtest1234", ct.ChatID)
	}
}

func liveDiffLines(ev ToolLiveEvent) []string {
	var lines []string
	for _, fd := range ev.Diffs {
		for _, h := range fd.Hunks {
			for _, ln := range h.Lines {
				lines = append(lines, ln.Text)
			}
		}
	}
	return lines
}

func checkLiveMultiEdit(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 7. Multi-file edit sets TargetExtra (+1 files) and does NOT false-mask Go code variable assignments in live diffs.
	alphaRead, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "alpha.go"},
	})
	if err != nil || alphaRead.IsError {
		t.Fatalf("read_file alpha.go failed: %v", err)
	}
	betaRead, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "beta.go"},
	})
	if err != nil || betaRead.IsError {
		t.Fatalf("read_file beta.go failed: %v", err)
	}
	multiPatch := "[alpha.go#" + liveTag(alphaRead) + "]\nPUT 3*:\n+func AlphaTarget(envTok string) string {\n+\ttoken := envTok\n+\treturn token\n+}\n\n" +
		"[beta.go#" + liveTag(betaRead) + "]\nPUT 3*:\n+func BetaTarget(initialToken string) string {\n+\tvar token string\n+\ttoken = initialToken\n+\treturn AlphaTarget(token)\n+}\n"
	editRes, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": multiPatch},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("multi-file edit failed: err=%v res=%v", err, editRes)
	}
	editEv := lc.last(t, "edit")
	if editEv.Count != 2 || editEv.TargetExtra != "+1 files" {
		t.Fatalf("expected multi-file edit TargetExtra=+1 files and Count=2, got count=%d extra=%q", editEv.Count, editEv.TargetExtra)
	}
	diffLines := liveDiffLines(editEv)
	joinedDiff := strings.Join(diffLines, "\n")
	if strings.Contains(joinedDiff, "{{secret:") || !strings.Contains(joinedDiff, "token = initialToken") {
		t.Fatalf("Go variable assignment was over-masked in live diff:\n%s", joinedDiff)
	}
}

func TestToolLiveEventsCaptureFilesContentAndMaskSecrets(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()

	ghSecret := "ghp_" + strings.Repeat("Z9y8", 9)
	initGitRepo(t, wsDir, map[string]string{
		"alpha.go": "package demo\n\nfunc AlphaTarget() string {\n\treturn \"hello\"\n}\n",
		"beta.go":  "package demo\n\nfunc BetaTarget() string {\n\treturn AlphaTarget()\n}\n",
		"env.txt":  "GITHUB_TOKEN=" + ghSecret + "\nSAFE_LINE=ok\n",
	})

	rt, lc, cleanup := newLiveCapture(t, wsDir)
	defer func() { _ = rt.Close() }()
	defer cleanup()

	checkLiveReadSecret(t, lc, ghSecret)
	checkLiveGrep(t, lc)
	checkLiveGlob(t, lc)
	checkLiveBatch(t, lc)
	checkLiveExecSecret(t, lc, ghSecret)
	callLiveMisc(t, lc, wsDir)
	checkLiveMisc(t, lc)
	checkLiveMultiEdit(t, lc)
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

func checkLiveCleanStatus(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 1. git_status on a clean repo emits a green "clean" entry (not empty).
	// Note: nested subrepo appears as untracked unless ignored; check subrepo itself which is clean.
	lc.call(t, "git_status", map[string]any{"path": "subrepo"})
	gsClean := lc.last(t, "git_status")
	if !liveHasMeta(gsClean, "clean", "true") || len(gsClean.Entries) != 1 || gsClean.Entries[0].Badge != "clean" {
		t.Errorf("clean git_status expected clean meta + entry, got meta=%+v entries=%+v", gsClean.Meta, gsClean.Entries)
	}
}

func checkLiveWriteFile(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 2. write_file new & overwrite emit mode/lines/bytes meta.
	lc.call(t, "write_file", map[string]any{"path": "notes.txt", "content": "alpha\nbeta\n"})
	wfNew := lc.last(t, "write_file")
	if !liveHasMeta(wfNew, "mode", "new") || !liveHasMeta(wfNew, "lines", "2") || !liveHasMeta(wfNew, "bytes", "") {
		t.Errorf("write_file new missing expected meta: %+v", wfNew.Meta)
	}
	lc.call(t, "write_file", map[string]any{"path": "notes.txt", "content": "alpha\nbeta\ngamma\n"})
	wfOver := lc.last(t, "write_file")
	if !liveHasMeta(wfOver, "mode", "overwrite") || !liveHasMeta(wfOver, "lines", "3") {
		t.Errorf("write_file overwrite missing expected meta: %+v", wfOver.Meta)
	}
}

func checkLiveGitCommit(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 3. git_commit emits stage_all meta, commit hash, and git output lines.
	lc.call(t, "git_commit", map[string]any{"message": "add notes", "paths": []string{"notes.txt"}})
	gcEv := lc.last(t, "git_commit")
	if !liveHasMeta(gcEv, "commit", "") || len(gcEv.Entries) < 2 {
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
}

func checkLiveExecLong(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 4. exec_command with long / multi-line command prepends full "$ ..." lines + "---" inside Body.
	longCmd := "echo line_one_marker\necho line_two_marker_" + strings.Repeat("x", 110)
	lc.call(t, "exec_command", map[string]any{"cmd": longCmd})
	execEv := lc.last(t, "exec_command")
	if execEv.Body == nil || len(execEv.Body.Lines) < 4 {
		t.Fatalf("exec_command long expected full command + divider + output in body, got %+v", execEv.Body)
	}
	if !strings.HasPrefix(execEv.Body.Lines[0], "$ echo line_one_marker") || execEv.Body.Lines[2] != "---" {
		t.Errorf("exec_command long body missing $ command header / divider: %+v", execEv.Body.Lines)
	}
}

func checkLiveProjectsFound(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 5. list_projects includes nested git repo and respects empty query without falling back to mounts.
	lc.call(t, "list_projects", map[string]any{})
	lpEv := lc.last(t, "list_projects")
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
}

func checkLiveProjectsEmpty(t *testing.T, lc *liveCapture) {
	t.Helper()
	lc.call(t, "list_projects", map[string]any{"query": "definitely_no_such_repo_xyz"})
	lpEmpty := lc.last(t, "list_projects")
	if lpEmpty.Count != 0 || lpEmpty.Pattern != "definitely_no_such_repo_xyz" || len(lpEmpty.Entries) != 1 || lpEmpty.Entries[0].Label != "(no matching projects found)" {
		t.Errorf("list_projects empty query unexpected event: count=%d pattern=%q entries=%+v", lpEmpty.Count, lpEmpty.Pattern, lpEmpty.Entries)
	}
}

func checkLiveProjectDoc(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 6. get_project_doc extracts AGENTS.md into source meta and Body.Title.
	lc.call(t, "get_project_doc", map[string]any{})
	docEv := lc.last(t, "get_project_doc")
	if !liveHasMeta(docEv, "source", "AGENTS.md") || docEv.Body == nil || docEv.Body.Title != "project_doc: AGENTS.md" {
		t.Errorf("get_project_doc expected source=AGENTS.md and title, got meta=%+v body=%+v", docEv.Meta, docEv.Body)
	}
}

func checkLiveSetRoot(t *testing.T, lc *liveCapture, wsDir string) {
	t.Helper()
	// 7. set_project_root emits a green root entry.
	lc.call(t, "set_project_root", map[string]any{"path": wsDir})
	sprEv := lc.last(t, "set_project_root")
	if len(sprEv.Entries) != 1 || sprEv.Entries[0].Badge != "root" {
		t.Errorf("set_project_root expected root entry, got %+v", sprEv.Entries)
	}
}

func checkLiveRemember(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 8. remember (multi-line -> Body), update_memory_note (single-line -> update entry), forget_memory_note (del entry).
	lc.call(t, "remember", map[string]any{"key": "arch", "value": "line one\nline two\nline three"})
	remEv := lc.last(t, "remember")
	if remEv.Body == nil || remEv.Body.Kind != "text" || len(remEv.Body.Lines) != 3 {
		t.Errorf("multi-line remember expected boxed body with 3 lines, got %+v", remEv.Body)
	}
}

func checkLiveMemoryNotes(t *testing.T, lc *liveCapture) {
	t.Helper()
	lc.call(t, "update_memory_note", map[string]any{"key": "arch", "value": "single line summary"})
	updEv := lc.last(t, "update_memory_note")
	if len(updEv.Entries) != 1 || updEv.Entries[0].Badge != "update" {
		t.Errorf("single-line update_memory_note expected update entry, got %+v", updEv.Entries)
	}
	lc.call(t, "forget_memory_note", map[string]any{"key": "arch"})
	delEv := lc.last(t, "forget_memory_note")
	if len(delEv.Entries) != 1 || delEv.Entries[0].Badge != "del" || delEv.Entries[0].Label != "arch" {
		t.Errorf("forget_memory_note expected del entry, got %+v", delEv.Entries)
	}
}

func checkLivePlanNote(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 9. update_plan with explanation emits note badge at index 0.
	lc.call(t, "update_plan", map[string]any{
		"explanation": "Re-scoped after reviewing nested repo",
		"plan": []map[string]any{
			{"step": "Verify tests", "status": "in_progress"},
		},
	})
	upEv := lc.last(t, "update_plan")
	if len(upEv.Entries) != 2 || upEv.Entries[0].Badge != "note" || upEv.Entries[1].Badge != "[>]" {
		t.Errorf("update_plan with explanation expected note + step entries, got %+v", upEv.Entries)
	}
}

func checkLiveClockTime(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 10. clock_curr_time emits time entries alongside value meta.
	lc.call(t, "clock_curr_time", map[string]any{})
	clkEv := lc.last(t, "clock_curr_time")
	if !liveHasMeta(clkEv, "value", "") || len(clkEv.Entries) < 2 || clkEv.Entries[0].Badge != "time" {
		t.Errorf("clock_curr_time expected value meta and time entries, got meta=%+v entries=%+v", clkEv.Meta, clkEv.Entries)
	}
}

func checkLiveSkillsRead(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 11. skills_read captures skill name and line count.
	lc.call(t, "skills_read", map[string]any{"name": "hashline-edit-verify"})
	skEv := lc.last(t, "skills_read")
	if skEv.Body == nil || skEv.Body.Title != "skill: hashline-edit-verify" || len(skEv.Body.Lines) == 0 {
		t.Errorf("skills_read expected titled body, got %+v", skEv.Body)
	}
}

func checkLiveEditMismatch(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 12a. edit tag mismatch emits universal detailed error card with resolved TargetPath.
	mismatchRes, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": "[main.go#DEAD]\nPUT 3:\n+func Hello() string {\n"},
	})
	if err != nil || !mismatchRes.IsError {
		t.Fatalf("expected edit tag mismatch error, got err=%v res=%+v", err, mismatchRes)
	}
	errEv := lc.last(t, "edit")
	if errEv.Status != "error" || !strings.HasSuffix(errEv.TargetPath, "main.go") {
		t.Errorf("failed edit expected status=error and TargetPath ending in main.go, got status=%q target=%q", errEv.Status, errEv.TargetPath)
	}
	if errEv.Body == nil || errEv.Body.Kind != "error" || errEv.Body.Badge != "error" {
		t.Fatalf("failed edit expected universal detailed error card, got %+v", errEv.Body)
	}
	if !strings.Contains(strings.Join(errEv.Body.Lines, "\n"), "tag mismatch") {
		t.Errorf("failed edit error card missing tag mismatch explanation:\n%s", strings.Join(errEv.Body.Lines, "\n"))
	}
}

func checkLiveEditWarn(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 12b. Syntax-breaking edit still writes (non-blocking) and emits a yellow BOUNDARY WARNING entry.
	readRes, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"path": "main.go"},
	})
	if err != nil || readRes.IsError {
		t.Fatalf("read_file main.go failed: %v", err)
	}
	tag := liveTag(readRes)
	brokenPatch := "[main.go#" + tag + "]\nPUT 3.=5:\n+func Hello() string {\n+\treturn \"broken\"\n"
	editWarnRes, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "edit",
		Arguments: map[string]any{"input": brokenPatch},
	})
	if err != nil || editWarnRes.IsError {
		t.Fatalf("expected non-blocking syntax edit to succeed with warning, got err=%v res=%+v", err, editWarnRes)
	}
	warnEv := lc.last(t, "edit")
	sawBoundaryWarn := false
	for _, ent := range warnEv.Entries {
		if ent.Badge == "warn" && strings.Contains(ent.Label, "BOUNDARY WARNING") {
			sawBoundaryWarn = true
		}
	}
	if !sawBoundaryWarn {
		t.Errorf("expected yellow BOUNDARY WARNING live entry on syntax-breaking edit, got entries=%+v", warnEv.Entries)
	}
}

func checkLiveNestedHint(t *testing.T, lc *liveCapture) {
	t.Helper()
	// 13. Nested repo passed to workspace emits detailed error card with Hint.
	hintRes, err := lc.cs.CallTool(lc.ctx, &mcp.CallToolParams{
		Name:      "git_status",
		Arguments: map[string]any{"workspace": "subrepo"},
	})
	if err != nil || !hintRes.IsError {
		t.Fatalf("expected git_status workspace error, got err=%v res=%+v", err, hintRes)
	}
	hintEv := lc.last(t, "git_status")
	if hintEv.Body == nil || hintEv.Body.Kind != "error" {
		t.Fatalf("expected detailed error card for nested repo hint, got %+v", hintEv.Body)
	}
	if !strings.Contains(strings.Join(hintEv.Body.Lines, "\n"), "path=") {
		t.Errorf("nested repo hint error card missing path= suggestion: %+v", hintEv.Body.Lines)
	}
}

func TestToolLiveEventsAllDetailedToolsAndErrorCards(t *testing.T) {
	t.Parallel()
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

	rt, lc, cleanup := newLiveCapture(t, wsDir)
	defer func() { _ = rt.Close() }()
	defer cleanup()

	checkLiveCleanStatus(t, lc)

	checkLiveWriteFile(t, lc)

	checkLiveGitCommit(t, lc)

	checkLiveExecLong(t, lc)

	checkLiveProjectsFound(t, lc)
	checkLiveProjectsEmpty(t, lc)

	checkLiveProjectDoc(t, lc)

	checkLiveSetRoot(t, lc, wsDir)

	checkLiveRemember(t, lc)
	checkLiveMemoryNotes(t, lc)

	checkLivePlanNote(t, lc)

	checkLiveClockTime(t, lc)

	checkLiveSkillsRead(t, lc)

	checkLiveEditMismatch(t, lc)

	checkLiveEditWarn(t, lc)

	checkLiveNestedHint(t, lc)
}
