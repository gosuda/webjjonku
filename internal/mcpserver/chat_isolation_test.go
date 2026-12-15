package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/workspace"
)

func initGitRepoForChatTest(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Tester"},
		{"config", "user.email", "tester@example.com"},
		{"add", "."},
		{"commit", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
}

func callMCPTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	return res
}

func TestMultiChatContextIsolationAndPersistence(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")

	sharedContent := strings.Join([]string{
		"line 1 alpha",
		"line 2 beta",
		"line 3 gamma",
		"line 4 delta",
		"line 5 epsilon",
		"line 6 zeta",
		"line 7 eta",
		"line 8 theta",
		"line 9 iota",
		"line 10 kappa",
		"line 11 lambda",
		"line 12 mu",
		"line 13 nu",
		"line 14 xi",
		"line 15 omicron",
		"line 16 pi",
		"line 17 rho",
		"line 18 sigma",
		"line 19 tau",
		"line 20 upsilon",
	}, "\n") + "\n"

	initGitRepoForChatTest(t, repoA, map[string]string{
		"only.txt":   "from-repo-A\n",
		"shared.txt": sharedContent,
		"editA.txt":  "a1\na2\na3\na4\n",
		"editB.txt":  "b1\nb2\nb3\nb4\n",
	})
	initGitRepoForChatTest(t, repoB, map[string]string{
		"only.txt": "from-repo-B\n",
	})

	newCfg := func() *config.Config {
		cfg := config.Default()
		cfg.Roots = []string{repoA, repoB}
		cfg.ActiveRoot = repoA
		cfg.AllowWrite = true
		cfg.AllowShell = true
		cfg.ShieldSecrets = true
		return cfg
	}

	rt, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    newCfg(),
		Version:   "test",
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	rtClosed := false
	defer func() {
		if !rtClosed {
			_ = rt.Close()
		}
	}()

	cs, cleanup := connectInMemoryClient(t, ctx, rt.Server())
	csClosed := false
	defer func() {
		if !csClosed {
			cleanup()
		}
	}()

	// 1. Server mints a short unique chat_id on initial get_agent_brief without chat_id
	// and echoes [chat: c_<12hex>] plus sandbox save instructions.
	briefA := callMCPTool(t, ctx, cs, "get_agent_brief", map[string]any{})
	if briefA.IsError {
		t.Fatalf("get_agent_brief A error: %s", firstTextContent(t, briefA))
	}
	textA := firstTextContent(t, briefA)
	idRE := regexp.MustCompile(`\[chat: (c_[0-9a-f]{12})\]$`)
	matchA := idRE.FindStringSubmatch(textA)
	if len(matchA) != 2 {
		t.Fatalf("expected short [chat: c_...] echo on briefA, got tail:\n%s", textA[max(0, len(textA)-200):])
	}
	chatA := matchA[1]
	if !strings.Contains(textA, "./.webjjonku_chat_id") {
		t.Fatalf("minted get_agent_brief missing sandbox ./.webjjonku_chat_id persistence guidance")
	}

	briefB := callMCPTool(t, ctx, cs, "get_agent_brief", map[string]any{})
	textB := firstTextContent(t, briefB)
	matchB := idRE.FindStringSubmatch(textB)
	if len(matchB) != 2 {
		t.Fatalf("expected short [chat: c_...] echo on briefB")
	}
	chatB := matchB[1]
	if chatA == chatB {
		t.Fatalf("two initial get_agent_brief calls received identical chat_id %q", chatA)
	}

	// Invalid chat_id is rejected cleanly.
	badRes := callMCPTool(t, ctx, cs, "get_environment", map[string]any{"chat_id": "../escape"})
	if !badRes.IsError || !strings.Contains(firstTextContent(t, badRes), "invalid chat_id") {
		t.Fatalf("expected invalid chat_id error, got isErr=%v text=%s", badRes.IsError, firstTextContent(t, badRes))
	}

	// 2. Per-chat activeRoot isolation via set_project_root.
	if r := callMCPTool(t, ctx, cs, "set_project_root", map[string]any{"chat_id": chatB, "path": repoB}); r.IsError {
		t.Fatalf("chatB set_project_root(repoB) failed: %s", firstTextContent(t, r))
	}
	onlyA := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatA, "path": "only.txt"})
	onlyB := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatB, "path": "only.txt"})
	if !strings.Contains(firstTextContent(t, onlyA), "from-repo-A") {
		t.Fatalf("chatA read only.txt leaked repoB: %s", firstTextContent(t, onlyA))
	}
	if !strings.Contains(firstTextContent(t, onlyB), "from-repo-B") {
		t.Fatalf("chatB read only.txt did not stay in repoB: %s", firstTextContent(t, onlyB))
	}

	// Switch chatB back to repoA to test same-repo multi-chat isolation.
	if r := callMCPTool(t, ctx, cs, "set_project_root", map[string]any{"chat_id": chatB, "path": repoA}); r.IsError {
		t.Fatalf("chatB set_project_root(repoA) failed: %s", firstTextContent(t, r))
	}

	// 3. Duplicate-read cache & LoopGuard isolation.
	readSharedA := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatA, "path": "shared.txt:1-5"})
	if readSharedA.IsError || !strings.Contains(firstTextContent(t, readSharedA), "line 1 alpha") {
		t.Fatalf("chatA read shared.txt:1-5 failed: %s", firstTextContent(t, readSharedA))
	}
	// First read of the exact same selector in chatB MUST return full content (not duplicate-read stub or loop warning).
	readSharedB := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatB, "path": "shared.txt:1-5"})
	txtSharedB := firstTextContent(t, readSharedB)
	if strings.Contains(txtSharedB, "Unchanged since earlier read") {
		t.Fatalf("chatB hit chatA's read cache on first read:\n%s", txtSharedB)
	}
	if strings.Contains(txtSharedB, "LOOP WARNING") {
		t.Fatalf("chatB hit chatA's loop detector on first read:\n%s", txtSharedB)
	}
	if !strings.Contains(txtSharedB, "line 1 alpha") {
		t.Fatalf("chatB first read missing file content:\n%s", txtSharedB)
	}
	// Second read in chatB DOES hit chatB's own cache.
	readSharedB2 := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatB, "path": "shared.txt:1-5"})
	if !strings.Contains(firstTextContent(t, readSharedB2), "Unchanged since earlier read") {
		t.Fatalf("chatB second read should hit its own read cache:\n%s", firstTextContent(t, readSharedB2))
	}

	// 4. Hashline SeenLines isolation: chatA reads lines 10-15, chatB tries to edit line 12 without reading it.
	readA10 := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatA, "path": "shared.txt:10-15"})
	tagRE := regexp.MustCompile(`\[shared\.txt#([0-9A-F]{4})\]`)
	tagMatch := tagRE.FindStringSubmatch(firstTextContent(t, readA10))
	if len(tagMatch) != 2 {
		t.Fatalf("failed to parse shared.txt tag from:\n%s", firstTextContent(t, readA10))
	}
	sharedTag := tagMatch[1]
	blindB := callMCPTool(t, ctx, cs, "edit", map[string]any{
		"chat_id": chatB,
		"input":   "[shared.txt#" + sharedTag + "]\nPUT 12:\n+line 12 hijacked",
	})
	if !blindB.IsError || !strings.Contains(firstTextContent(t, blindB), "Unseen anchor lines") {
		t.Fatalf("chatB should receive Unseen anchor lines for lines only chatA observed, got isErr=%v text=%s", blindB.IsError, firstTextContent(t, blindB))
	}

	// 5. Hashline @name clipboard isolation: chatA cuts @buf from editA.txt, chatB cuts @buf from editB.txt.
	readEditA := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatA, "path": "editA.txt"})
	readEditB := callMCPTool(t, ctx, cs, "read_file", map[string]any{"chat_id": chatB, "path": "editB.txt"})
	tagA := regexp.MustCompile(`\[editA\.txt#([0-9A-F]{4})\]`).FindStringSubmatch(firstTextContent(t, readEditA))[1]
	tagB := regexp.MustCompile(`\[editB\.txt#([0-9A-F]{4})\]`).FindStringSubmatch(firstTextContent(t, readEditB))[1]

	cutA := callMCPTool(t, ctx, cs, "edit", map[string]any{
		"chat_id": chatA,
		"input":   "[editA.txt#" + tagA + "]\nCUT 2.=2 @buf",
	})
	if cutA.IsError {
		t.Fatalf("chatA CUT @buf failed: %s", firstTextContent(t, cutA))
	}
	tagA2 := regexp.MustCompile(`\[editA\.txt#([0-9A-F]{4})\]`).FindStringSubmatch(firstTextContent(t, cutA))[1]

	cutB := callMCPTool(t, ctx, cs, "edit", map[string]any{
		"chat_id": chatB,
		"input":   "[editB.txt#" + tagB + "]\nCUT 2.=2 @buf",
	})
	if cutB.IsError {
		t.Fatalf("chatB CUT @buf failed: %s", firstTextContent(t, cutB))
	}

	// chatA pastes @buf back: MUST paste "a2", NEVER "b2" from chatB!
	pasteA := callMCPTool(t, ctx, cs, "edit", map[string]any{
		"chat_id": chatA,
		"input":   "[editA.txt#" + tagA2 + "]\nPUT >$ @buf",
	})
	if pasteA.IsError {
		t.Fatalf("chatA PUT @buf failed: %s", firstTextContent(t, pasteA))
	}
	editABytes, err := os.ReadFile(filepath.Join(repoA, "editA.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(editABytes), "b2") || !strings.Contains(string(editABytes), "a2") {
		t.Fatalf("chatA @buf clipboard was contaminated by chatB: %q", string(editABytes))
	}

	// 6. show_diff(since="last_diff") cursor isolation.
	diffB := callMCPTool(t, ctx, cs, "show_diff", map[string]any{"chat_id": chatB, "since": "last_diff"})
	if diffB.IsError || !strings.Contains(firstTextContent(t, diffB), "editB.txt") {
		t.Fatalf("chatB show_diff unexpected: %s", firstTextContent(t, diffB))
	}
	// Even after chatB advanced its cursor, chatA's cursor has NOT advanced yet.
	diffA := callMCPTool(t, ctx, cs, "show_diff", map[string]any{"chat_id": chatA, "since": "last_diff"})
	if diffA.IsError || strings.Contains(firstTextContent(t, diffA), "No changes.") || !strings.Contains(firstTextContent(t, diffA), "editA.txt") {
		t.Fatalf("chatB show_diff wrongly advanced chatA's cursor:\n%s", firstTextContent(t, diffA))
	}

	// 7. update_plan isolation + workspace-shared remember Notes.
	if r := callMCPTool(t, ctx, cs, "remember", map[string]any{"chat_id": chatA, "key": "arch", "value": "shared-note-value"}); r.IsError {
		t.Fatalf("remember failed: %s", firstTextContent(t, r))
	}
	if r := callMCPTool(t, ctx, cs, "update_plan", map[string]any{
		"chat_id": chatA,
		"plan":    []map[string]any{{"step": "chatA exclusive step", "status": "in_progress"}},
	}); r.IsError {
		t.Fatalf("chatA update_plan failed: %s", firstTextContent(t, r))
	}
	if r := callMCPTool(t, ctx, cs, "update_plan", map[string]any{
		"chat_id": chatB,
		"plan":    []map[string]any{{"step": "chatB exclusive step", "status": "pending"}},
	}); r.IsError {
		t.Fatalf("chatB update_plan failed: %s", firstTextContent(t, r))
	}

	recallA := firstTextContent(t, callMCPTool(t, ctx, cs, "recall", map[string]any{"chat_id": chatA}))
	recallB := firstTextContent(t, callMCPTool(t, ctx, cs, "recall", map[string]any{"chat_id": chatB}))
	if !strings.Contains(recallA, "chatA exclusive step") || strings.Contains(recallA, "chatB exclusive step") {
		t.Fatalf("chatA plan leaked or missing:\n%s", recallA)
	}
	if !strings.Contains(recallB, "chatB exclusive step") || strings.Contains(recallB, "chatA exclusive step") {
		t.Fatalf("chatB plan leaked or missing:\n%s", recallB)
	}
	// Shared workspace note is visible to both chats.
	if !strings.Contains(recallA, "shared-note-value") || !strings.Contains(recallB, "shared-note-value") {
		t.Fatalf("workspace-shared remember note missing in recallA=%q or recallB=%q", recallA, recallB)
	}

	// 8. Soft warning when chat_id is omitted while multiple chats are active.
	omitted := callMCPTool(t, ctx, cs, "clock_curr_time", map[string]any{})
	if omitted.IsError || !strings.Contains(firstTextContent(t, omitted), "WARN: chat_id omitted") {
		t.Fatalf("expected multi-chat omission warning, got:\n%s", firstTextContent(t, omitted))
	}

	// 9. Exec session ownership isolation (Unix shell).
	if runtime.GOOS != "windows" {
		execA := callMCPTool(t, ctx, cs, "exec_command", map[string]any{
			"chat_id":       chatA,
			"cmd":           "sleep 10",
			"yield_time_ms": 150,
		})
		sidMatch := regexp.MustCompile(`session_id=(\d+)`).FindStringSubmatch(firstTextContent(t, execA))
		if len(sidMatch) != 2 {
			t.Fatalf("expected running session_id from chatA exec_command:\n%s", firstTextContent(t, execA))
		}
		sid, _ := strconv.Atoi(sidMatch[1])

		// chatB cannot touch chatA's session and does not see it in error hints.
		hijackB := callMCPTool(t, ctx, cs, "write_stdin", map[string]any{
			"chat_id":    chatB,
			"session_id": sid,
		})
		if !hijackB.IsError || !strings.Contains(firstTextContent(t, hijackB), "no active sessions") {
			t.Fatalf("chatB should not see or access chatA's exec session: isErr=%v text=%s", hijackB.IsError, firstTextContent(t, hijackB))
		}

		// chatA cleanly terminates its own session.
		killA := callMCPTool(t, ctx, cs, "write_stdin", map[string]any{
			"chat_id":    chatA,
			"session_id": sid,
			"force_kill": true,
		})
		if killA.IsError {
			t.Fatalf("chatA failed to terminate own session: %s", firstTextContent(t, killA))
		}
	}

	// 10. Disk persistence across Hub/Runtime restart: switch chatB to repoB, restart Runtime,
	// and verify chatB rehydrates activeRoot=repoB and chatA retains its Plan on repoA.
	if r := callMCPTool(t, ctx, cs, "set_project_root", map[string]any{"chat_id": chatB, "path": repoB}); r.IsError {
		t.Fatalf("chatB set_project_root(repoB) failed: %s", firstTextContent(t, r))
	}
	csClosed = true
	cleanup()
	rtClosed = true
	_ = rt.Close()

	rt2, err := NewRuntime(ctx, RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    newCfg(),
		Version:   "test",
	})
	if err != nil {
		t.Fatalf("NewRuntime restart: %v", err)
	}
	defer func() { _ = rt2.Close() }()

	cs2, cleanup2 := connectInMemoryClient(t, ctx, rt2.Server())
	defer cleanup2()

	afterRestartB := callMCPTool(t, ctx, cs2, "read_file", map[string]any{"chat_id": chatB, "path": "only.txt"})
	if afterRestartB.IsError || !strings.Contains(firstTextContent(t, afterRestartB), "from-repo-B") {
		t.Fatalf("chatB activeRoot did not rehydrate after Runtime restart: isErr=%v text=%s", afterRestartB.IsError, firstTextContent(t, afterRestartB))
	}
	briefA2 := firstTextContent(t, callMCPTool(t, ctx, cs2, "get_agent_brief", map[string]any{"chat_id": chatA}))
	if !strings.Contains(briefA2, "chatA exclusive step") || strings.Contains(briefA2, "chatB exclusive step") {
		t.Fatalf("chatA Plan did not survive Runtime restart cleanly:\n%s", briefA2)
	}
	if !strings.Contains(briefA2, "- Chat ID: "+chatA+"\n") {
		t.Fatalf("reattached get_agent_brief should show existing Chat ID without NEW banner:\n%s", briefA2)
	}

	// 11. session_handoff isolates FileOps and embeds chat_id in ResumePrompt.
	if r := callMCPTool(t, ctx, cs2, "read_file", map[string]any{"chat_id": chatA, "path": "editA.txt", "force": true}); r.IsError {
		t.Fatalf("chatA read editA.txt failed: %s", firstTextContent(t, r))
	}
	if r := callMCPTool(t, ctx, cs2, "read_file", map[string]any{"chat_id": chatB, "path": "only.txt", "force": true}); r.IsError {
		t.Fatalf("chatB read only.txt failed: %s", firstTextContent(t, r))
	}
	handoffA := callMCPTool(t, ctx, cs2, "session_handoff", map[string]any{
		"chat_id": chatA,
		"goal":    "continue chatA task",
	})
	if handoffA.IsError {
		t.Fatalf("chatA session_handoff failed: %s", firstTextContent(t, handoffA))
	}
	handoffTextA := firstTextContent(t, handoffA)
	if !strings.Contains(handoffTextA, "editA.txt") || strings.Contains(handoffTextA, "only.txt") {
		t.Fatalf("chatA handoff FileOps leaked chatB:\n%s", handoffTextA)
	}
	if !strings.Contains(handoffTextA, `get_agent_brief(chat_id="`+chatA+`")`) {
		t.Fatalf("chatA handoff ResumePrompt missing chat_id:\n%s", handoffTextA)
	}
}

func TestSessionStoreRestoresChatWhenMountReturns(t *testing.T) {
	t.Parallel()
	ws, err := workspace.NewManager(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	attach := func(root string) workspace.Mount {
		t.Helper()
		mt, err := ws.AttachMount(workspace.Mount{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		return mt
	}
	a, b := attach(t.TempDir()), attach(t.TempDir())
	store := NewSessionStore(t.TempDir(), nil, nil)
	const (
		selected = "c_000000000001"
		cold     = "c_000000000002"
		switched = "c_000000000003"
		unsaved  = "c_000000000004"
	)
	for _, chat := range []string{selected, unsaved} {
		if _, err := ws.SetActiveRootFor(t.Context(), chat, b.Root, false); err != nil {
			t.Fatal(err)
		}
		ws.AckWorkspaceChangedFor(chat)
	}
	for _, chat := range []string{selected, cold, switched} {
		store.SaveActiveRoot(chat, b.Root)
	}
	check := func(chat, want string, changed bool) {
		t.Helper()
		store.TouchAndHydrate(chat, ws)
		res, err := ws.ResolvePathFor(chat, ".")
		if err != nil || res.AbsPath != want {
			t.Fatalf("%s resolved . to %q, %v; want %q", chat, res.AbsPath, err, want)
		}
		if got := ws.WorkspaceChangedFor(chat); got != changed {
			t.Fatalf("%s changed = %v, want %v", chat, got, changed)
		}
	}
	check(selected, b.Root, false)
	if err := ws.DetachMount(b.ID); err != nil {
		t.Fatal(err)
	}
	check(selected, a.Root, true)
	check(unsaved, a.Root, true)
	ws.AckWorkspaceChangedFor(unsaved)
	check(cold, a.Root, false)
	check(switched, a.Root, false)
	if _, err := ws.SetActiveRootFor(t.Context(), switched, a.Root, false); err != nil {
		t.Fatal(err)
	}
	attach(b.Root)
	check(selected, b.Root, true)
	check(unsaved, b.Root, true)
	check(cold, b.Root, false)
	check(switched, a.Root, false)
}

func TestSessionStoreCachesAbsentButNotUnreadableSelection(t *testing.T) {
	t.Parallel()
	ws, err := workspace.NewManager([]string{t.TempDir(), t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	store := NewSessionStore(t.TempDir(), nil, nil)
	const absent, broken = "c_000000000001", "c_000000000002"
	store.TouchAndHydrate(absent, ws)
	if !ws.RefreshCachedChatRoot(absent) {
		t.Fatal("missing session record should cache the default")
	}
	roots := ws.Roots()
	store.SaveActiveRoot(broken, roots[1])
	_, file, _ := store.sessionPaths(broken)
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.TouchAndHydrate(broken, ws)
	if got := ws.ActiveRootFor(broken); got != roots[0] || ws.RefreshCachedChatRoot(broken) {
		t.Fatalf("unreadable record was cached as a selection: root = %q", got)
	}
	store.SaveActiveRoot(broken, roots[1])
	store.TouchAndHydrate(broken, ws)
	if got := ws.ActiveRootFor(broken); got != roots[1] {
		t.Fatalf("root after record repair = %q, want %q", got, roots[1])
	}
}

func TestSessionStoreRetriesMissingChatDirectory(t *testing.T) {
	t.Parallel()
	ws, err := workspace.NewManager([]string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	store := NewSessionStore(t.TempDir(), nil, nil)
	const chat = "c_000000000001"
	root := filepath.Join(ws.ActiveRoot(), "project")
	store.SaveActiveRoot(chat, root)
	store.TouchAndHydrate(chat, ws)
	if got := ws.ActiveRootFor(chat); got != ws.ActiveRoot() || ws.RefreshCachedChatRoot(chat) {
		t.Fatalf("missing directory was cached as a selection: root = %q", got)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	store.TouchAndHydrate(chat, ws)
	if got := ws.ActiveRootFor(chat); got != root || ws.WorkspaceChangedFor(chat) {
		t.Fatalf("restored root = %q, changed=%v; want %q, changed=false", got, ws.WorkspaceChangedFor(chat), root)
	}
}

func TestSessionStoreRehydratesAfterWorkspaceOnlyEviction(t *testing.T) {
	t.Parallel()
	ws, err := workspace.NewManager([]string{t.TempDir(), t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	store := NewSessionStore(t.TempDir(), nil, nil)
	const chat = "c_000000000000"
	roots := ws.Roots()
	if _, err := ws.SetActiveRootFor(t.Context(), chat, roots[1], false); err != nil {
		t.Fatal(err)
	}
	store.SaveActiveRoot(chat, roots[1])
	ws.AckWorkspaceChangedFor(chat)
	guard := store.GuardFor(chat)
	for i := range workspace.MaxChatSessions {
		other := "c_" + strconv.Itoa(100000000000+i)
		if !ws.RestoreActiveRootFor(other, roots[0]) {
			t.Fatalf("could not bind %s", other)
		}
	}
	if got := ws.ActiveRootFor(chat); got != roots[0] || store.GuardFor(chat) != guard {
		t.Fatalf("expected only the workspace override to be evicted, active root = %q", got)
	}
	store.TouchAndHydrate(chat, ws)
	if got := ws.ActiveRootFor(chat); got != roots[1] || ws.WorkspaceChangedFor(chat) {
		t.Fatalf("rehydrated root = %q, changed=%v; want %q, changed=false", got, ws.WorkspaceChangedFor(chat), roots[1])
	}
	if _, err := ws.SetActiveRootFor(t.Context(), chat, roots[0], false); err != nil {
		t.Fatal(err)
	}
	store.TouchAndHydrate(chat, ws)
	if got := ws.ActiveRootFor(chat); got != roots[0] || !ws.WorkspaceChangedFor(chat) {
		t.Fatalf("newer switch lost: root = %q, changed=%v; want %q, changed=true", got, ws.WorkspaceChangedFor(chat), roots[0])
	}
}

func TestSessionStoreHighCapacityLRURehydration(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Roots = []string{repoA, repoB}
	cfg.ActiveRoot = repoA
	rt, err := NewRuntime(context.Background(), RuntimeOptions{
		ConfigDir: cfgDir,
		Config:    cfg,
		Version:   "test",
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if MaxInMemorySessions < 1024 {
		t.Fatalf("MaxInMemorySessions = %d, want >= 1024", MaxInMemorySessions)
	}

	// Persist activeRoot=repoB for chat-0, then touch MaxInMemorySessions+10 other chats
	// to evict chat-0 from the hot in-memory LRU, and verify chat-0 rehydrates from disk.
	const targetChat = "c_000000000000"
	rt.Sessions().SaveActiveRoot(targetChat, repoB)
	for i := 1; i <= MaxInMemorySessions+10; i++ {
		cid := "c_" + strconv.Itoa(100000000000+i)
		rt.Sessions().GuardFor(cid)
	}
	wantRepoB := repoB
	if canon, err := filepath.EvalSymlinks(repoB); err == nil {
		wantRepoB = canon
	}
	rt.Sessions().TouchAndHydrate(targetChat, rt.Workspace())
	if got := rt.ActiveRootFor(targetChat); got != wantRepoB {
		t.Fatalf("evicted chat did not rehydrate activeRoot from disk: got %q, want %q", got, wantRepoB)
	}
}
