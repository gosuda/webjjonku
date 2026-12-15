package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/memory"
	"gosuda.org/webjjonku/internal/search"
	"gosuda.org/webjjonku/internal/skills"
	"gosuda.org/webjjonku/internal/snapcompact"
	"gosuda.org/webjjonku/internal/workspace"
)

type testHarness struct {
	t           *testing.T
	base        string
	repo        string
	cfgDir      string
	snapDir     string
	cfg         *config.Config
	ws          *workspace.Manager
	edits       *hashline.EditStore
	artifacts   *artifact.Store
	guard       *loopguard.Guard
	searchEng   *search.Engine
	lspPool     *lsp.Pool
	execMgr     *execmgr.Manager
	checkpoints *gitops.CheckpointManager
	memStore    *memory.Store
	skillsReg   *skills.Registry
	snapEng     *snapcompact.Engine
	deps        *Deps
	toolMap     map[string]ToolDef
}

func newTestHarness(t *testing.T, withGit bool) *testHarness {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	repo := filepath.Join(base, "repo")
	cfgDir := filepath.Join(base, "config")
	snapDir := filepath.Join(base, "snaps")
	for _, d := range []string{repo, cfgDir, snapDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	if withGit {
		initTestGitRepo(t, repo)
	}

	cfg := config.Default()
	cfg.Roots = []string{repo}
	cfg.ActiveRoot = repo

	ws, err := workspace.NewManager(
		[]string{repo},
		repo,
		workspace.WithConfigDir(cfgDir),
		workspace.WithWorktreeCreator(gitops.DetachedWorktreeCreator),
	)
	if err != nil {
		t.Fatalf("new workspace manager: %v", err)
	}

	edits := hashline.NewEditStore()
	artifacts := artifact.NewStore(repo)
	guard := loopguard.NewGuard()
	searchEng := search.NewEngine(ws, edits, artifacts, guard)
	lspPool := lsp.NewPool(lsp.WithLookPath(func(string) (string, error) {
		return "", errors.New("not installed in test")
	}))
	execMgr := execmgr.New(execmgr.WithArtifactStore(artifacts), execmgr.WithDefaultWorkdir(repo))
	checkpoints := gitops.NewCheckpointManager(artifacts)
	memStore := memory.NewStore(cfgDir)
	skillsReg := skills.NewRegistry(skills.DiscoverOptions{
		WorkspaceRoot: repo,
		ConfigDir:     cfgDir,
		HomeDir:       base,
	})
	snapEng, err := snapcompact.NewEngine(snapcompact.OptionsFromConfig(cfg.SnapCompact))
	if err != nil {
		t.Fatalf("new snapcompact engine: %v", err)
	}

	fixedNow := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	h := &testHarness{
		t:           t,
		base:        base,
		repo:        repo,
		cfgDir:      cfgDir,
		snapDir:     snapDir,
		cfg:         cfg,
		ws:          ws,
		edits:       edits,
		artifacts:   artifacts,
		guard:       guard,
		searchEng:   searchEng,
		lspPool:     lspPool,
		execMgr:     execMgr,
		checkpoints: checkpoints,
		memStore:    memStore,
		skillsReg:   skillsReg,
		snapEng:     snapEng,
	}

	h.deps = &Deps{
		Config:      func() *config.Config { return h.cfg },
		Workspace:   ws,
		Edits:       edits,
		Search:      func() *search.Engine { return h.searchEng },
		LSP:         lspPool,
		Exec:        execMgr,
		Checkpoints: checkpoints,
		Memory:      memStore,
		Skills:      skillsReg,
		Artifacts:   func() *artifact.Store { return h.artifacts },
		Guard:       guard,
		SnapCompact: snapEng,
		SnapDir:     func(string) string { return h.snapDir },
		Now:         func() time.Time { return fixedNow },
	}

	h.toolMap = make(map[string]ToolDef, 32)
	for _, def := range All(h.deps) {
		h.toolMap[def.Name] = def
	}

	t.Cleanup(func() {
		_ = execMgr.Close()
		_ = lspPool.Close()
		_ = checkpoints.Close()
		_ = ws.Close()
	})

	return h
}

func (h *testHarness) call(name string, args any) ToolOutcome {
	h.t.Helper()
	def, ok := h.toolMap[name]
	if !ok {
		h.t.Fatalf("tool %q not found", name)
	}
	var raw []byte
	if args == nil {
		raw = []byte("{}")
	} else {
		var err error
		raw, err = json.Marshal(args)
		if err != nil {
			h.t.Fatalf("marshal args for %s: %v", name, err)
		}
	}
	return def.Handler(context.Background(), raw)
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=WebJjonku Test",
			"GIT_AUTHOR_EMAIL=test@webjjonku.local",
			"GIT_COMMITTER_NAME=WebJjonku Test",
			"GIT_COMMITTER_EMAIL=test@webjjonku.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "WebJjonku Test")
	runGit("config", "user.email", "test@webjjonku.local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test Project\nInitial readme.\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

type wireSpec struct {
	name             string
	readOnly         bool
	idempotent       bool
	requiresWrite    bool
	requiresShell    bool
	requiresGitPush  bool
	mutatesWorkspace bool
}

func wireExpectedSpecs() []wireSpec {
	return []wireSpec{
		// Category A: Workspace & Context Bootstrap (1-5)
		{"get_agent_brief", true, true, false, false, false, false},
		{"list_projects", true, true, false, false, false, false},
		{"set_project_root", false, true, false, false, false, false},
		{"get_environment", true, true, false, false, false, false},
		{"get_project_doc", true, true, false, false, false, false},
		// Category B: Smart Filesystem, Hashline v2 Edit & Search (6-13)
		{"read_file", true, true, false, false, false, false},
		{"batch_read", true, true, false, false, false, false},
		{"write_file", false, false, true, false, false, true},
		{"edit", false, false, true, false, false, true},
		{"list_directory", true, true, false, false, false, false},
		{"tree", true, true, false, false, false, false},
		{"glob", true, true, false, false, false, false},
		{"grep", true, true, false, false, false, false},
		// Category C: Semantic Code Intelligence (14)
		{"lsp", false, false, false, false, false, false},
		// Category D: Unified Shell Exec (15-16)
		{"exec_command", false, false, false, true, false, true},
		{"write_stdin", false, false, false, true, false, true},
		// Category E: Git & Incremental Diff Checkpoints (17-21)
		{"git_status", true, true, false, false, false, false},
		{"git_log", true, true, false, false, false, false},
		{"show_diff", true, true, false, false, false, false},
		{"git_commit", false, false, true, false, false, true},
		{"git_push", false, false, false, false, true, true},
		// Category F: Persistent Working Memory, Plan & Handoff (22-27)
		{"recall", true, true, false, false, false, false},
		{"remember", false, false, true, false, false, false},
		{"update_memory_note", false, true, true, false, false, false},
		{"forget_memory_note", false, true, true, false, false, false},
		{"update_plan", false, true, true, false, false, false},
		{"session_handoff", false, false, true, false, false, true},
		// Category G: Progressive Skills Disclosure (28-29)
		{"skills_list", true, true, false, false, false, false},
		{"skills_read", true, true, false, false, false, false},
		// Category H: Multimodal, Visual Compaction & Utilities (30-32)
		{"view_image", true, true, false, false, false, false},
		{"pack_to_frames", true, true, false, false, false, false},
		{"clock_curr_time", true, true, false, false, false, false},
	}
}

func assertToolFlags(t *testing.T, i int, got ToolDef, want wireSpec) {
	t.Helper()
	if got.Name != want.name {
		t.Errorf("tool[%d] name = %q, want %q", i, got.Name, want.name)
	}
	if got.ReadOnly != want.readOnly {
		t.Errorf("tool %s ReadOnly = %v, want %v", got.Name, got.ReadOnly, want.readOnly)
	}
	if got.Idempotent != want.idempotent {
		t.Errorf("tool %s Idempotent = %v, want %v", got.Name, got.Idempotent, want.idempotent)
	}
	if got.RequiresWrite != want.requiresWrite {
		t.Errorf("tool %s RequiresWrite = %v, want %v", got.Name, got.RequiresWrite, want.requiresWrite)
	}
	if got.RequiresShell != want.requiresShell {
		t.Errorf("tool %s RequiresShell = %v, want %v", got.Name, got.RequiresShell, want.requiresShell)
	}
	if got.RequiresGitPush != want.requiresGitPush {
		t.Errorf("tool %s RequiresGitPush = %v, want %v", got.Name, got.RequiresGitPush, want.requiresGitPush)
	}
	if got.MutatesWorkspace != want.mutatesWorkspace {
		t.Errorf("tool %s MutatesWorkspace = %v, want %v", got.Name, got.MutatesWorkspace, want.mutatesWorkspace)
	}
	if err := ValidateToolDef(got); err != nil {
		t.Errorf("ValidateToolDef(%s): %v", got.Name, err)
	}
}

func assertToolWire(t *testing.T, got ToolDef, want wireSpec) {
	t.Helper()
	mcpNormal := BuildMCPTool(got, false)
	rawNormal, err := json.Marshal(mcpNormal)
	if err != nil {
		t.Fatalf("marshal mcp tool %s: %v", got.Name, err)
	}
	if !bytes.Contains(rawNormal, []byte(`"destructiveHint":false`)) {
		t.Errorf("tool %s wire JSON missing explicit destructiveHint:false: %s", got.Name, string(rawNormal))
	}
	if !bytes.Contains(rawNormal, []byte(`"openWorldHint":false`)) {
		t.Errorf("tool %s wire JSON missing explicit openWorldHint:false: %s", got.Name, string(rawNormal))
	}
	if mcpNormal.Annotations.ReadOnlyHint != want.readOnly {
		t.Errorf("tool %s normal ReadOnlyHint = %v, want %v", got.Name, mcpNormal.Annotations.ReadOnlyHint, want.readOnly)
	}
	if mcpNormal.Annotations.IdempotentHint != want.idempotent {
		t.Errorf("tool %s normal IdempotentHint = %v, want %v", got.Name, mcpNormal.Annotations.IdempotentHint, want.idempotent)
	}
	mcpForceRO := BuildMCPTool(got, true)
	if !mcpForceRO.Annotations.ReadOnlyHint {
		t.Errorf("tool %s forceReadOnly ReadOnlyHint must be true", got.Name)
	}
}

func TestExact32ToolsWireContract(t *testing.T) {
	h := newTestHarness(t, false)
	allTools := All(h.deps)
	expected := wireExpectedSpecs()
	if len(allTools) != len(expected) {
		t.Fatalf("expected %d tools, got %d", len(expected), len(allTools))
	}
	for i, want := range expected {
		got := allTools[i]
		assertToolFlags(t, i, got, want)
		assertToolWire(t, got, want)
	}
}

func seedWorkspaceDocs(t *testing.T, h *testHarness) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.repo, "AGENTS.md"), []byte("Rule 1: Always verify tests.\n"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	subProj := filepath.Join(h.repo, "subapp")
	if err := os.MkdirAll(subProj, 0o755); err != nil {
		t.Fatalf("mkdir subapp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subProj, "go.mod"), []byte("module example.com/subapp\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	return subProj
}

func assertEnvironmentTool(t *testing.T, h *testHarness) {
	t.Helper()
	envOut := h.call("get_environment", nil)
	if envOut.IsError {
		t.Fatalf("get_environment failed: %s", envOut.Text)
	}
	for _, want := range []string{runtime.GOOS, runtime.GOARCH, h.repo, "allowWrite=true", "allowShell=true", "git.allowPush=true"} {
		if !strings.Contains(envOut.Text, want) {
			t.Errorf("get_environment output missing %q:\n%s", want, envOut.Text)
		}
	}
}

func assertDocAndProjectList(t *testing.T, h *testHarness) {
	t.Helper()
	docOut := h.call("get_project_doc", nil)
	if docOut.IsError || !strings.Contains(docOut.Text, "Rule 1: Always verify tests.") || !strings.Contains(docOut.Text, "--- project-doc ---") {
		t.Fatalf("unexpected get_project_doc output: isErr=%v text=%s", docOut.IsError, docOut.Text)
	}
	listOut := h.call("list_projects", map[string]any{"query": "subapp", "limit": 10})
	if listOut.IsError || !strings.Contains(listOut.Text, "subapp") || !strings.Contains(listOut.Text, "example.com/subapp") {
		t.Fatalf("unexpected list_projects output: isErr=%v text=%s", listOut.IsError, listOut.Text)
	}
}

func assertRootSwitchAndBrief(t *testing.T, h *testHarness, subProj string) {
	t.Helper()
	switchOut := h.call("set_project_root", map[string]any{"path": subProj})
	if switchOut.IsError {
		t.Fatalf("set_project_root failed: %s", switchOut.Text)
	}
	if !h.ws.WorkspaceChanged() {
		t.Errorf("expected WorkspaceChanged() to be true after switching active root")
	}
	switchBack := h.call("set_project_root", map[string]any{"path": h.repo})
	if switchBack.IsError {
		t.Fatalf("set_project_root back failed: %s", switchBack.Text)
	}
	briefOut := h.call("get_agent_brief", nil)
	if briefOut.IsError {
		t.Fatalf("get_agent_brief failed: %s", briefOut.Text)
	}
	if h.ws.WorkspaceChanged() {
		t.Errorf("expected get_agent_brief to acknowledge WorkspaceChanged()")
	}
	for _, want := range []string{"## Environment", "## Skills", "--- project-doc ---", "Rule 1: Always verify tests."} {
		if !strings.Contains(briefOut.Text, want) {
			t.Errorf("get_agent_brief missing %q", want)
		}
	}
}

func TestWorkspaceToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, true)
	subProj := seedWorkspaceDocs(t, h)
	assertEnvironmentTool(t, h)
	assertDocAndProjectList(t, h)
	assertRootSwitchAndBrief(t, h, subProj)
}

func TestReadOnlyRootSelectionDoesNotCreateAWorktree(t *testing.T) {
	tmp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(key, tmp)
	}
	h := newTestHarness(t, true)
	h.cfg.AllowWrite = false
	target := filepath.Join(h.repo, "subproject")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	before := h.ws.Roots()
	out := h.call("set_project_root", map[string]any{"path": h.repo, "create_worktree": true})
	if !out.IsError || !strings.Contains(out.Text, "allowWrite") {
		t.Fatalf("expected set_project_root with create_worktree=true to fail when allowWrite=false, got: %s", out.Text)
	}
	if !slices.Equal(h.ws.Roots(), before) {
		t.Fatalf("roots changed after rejected set_project_root: got %v, want %v", h.ws.Roots(), before)
	}
	if h.ws.ActiveRoot() != h.repo {
		t.Fatalf("active root changed after rejected set_project_root: got %q, want %q", h.ws.ActiveRoot(), h.repo)
	}
	registrations, err := exec.CommandContext(t.Context(), "git", "-C", h.repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	if count := strings.Count("\n"+string(registrations), "\nworktree "); count != 1 {
		t.Fatalf("expected exactly 1 worktree registration, got %d: %s", count, string(registrations))
	}
	out = h.call("set_project_root", map[string]any{"path": target, "create_worktree": false})
	if out.IsError {
		t.Fatalf("set_project_root to existing target without worktree failed: %s", out.Text)
	}
	if h.ws.ActiveRoot() != target {
		t.Fatalf("active root = %q, want %q", h.ws.ActiveRoot(), target)
	}
}

func TestGlobBoundsOversizedRequests(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t, false)
	for i := range 501 {
		if err := os.WriteFile(filepath.Join(h.repo, strconv.Itoa(i)+".log"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := h.call("glob", map[string]any{"pattern": "*.log", "limit": 501})
	if got.IsError || !strings.Contains(got.Text, "1 more matches omitted") {
		t.Fatalf("expected one omitted match beyond the public limit: %s", got.Text)
	}
}

func TestGrepArgumentBoundary(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t, false)
	if err := os.WriteFile(filepath.Join(h.repo, "match.txt"), []byte("webjjonku\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := h.call("grep", map[string]any{
		"pattern":      "WEBJJONKU",
		"path":         ".",
		"include_glob": "*.txt",
		"context":      0,
		"ignore_case":  true,
		"files_only":   true,
		"skip":         0,
		"max_results":  1,
	})
	if got.IsError || !strings.Contains(got.Text, "match.txt") {
		t.Fatalf("grep with supported arguments failed: %s", got.Text)
	}
	for _, extra := range []string{"max_bytes", "undocumented"} {
		res := h.call("grep", map[string]any{"pattern": "webjjonku", extra: 1})
		if !res.IsError || !strings.Contains(res.Text, extra) {
			t.Errorf("grep accepted an unsupported argument %q: %s", extra, res.Text)
		}
	}
}

func writeHelloFixture(t *testing.T, h *testHarness) string {
	t.Helper()
	wOut := h.call("write_file", map[string]any{
		"path":    "src/hello.go",
		"content": "package main\n\nfunc hello() string {\n\treturn \"hi\"\n}\n",
	})
	if wOut.IsError {
		t.Fatalf("write_file failed: %s", wOut.Text)
	}
	if len(wOut.ModifiedFiles) != 1 || filepath.ToSlash(wOut.ModifiedFiles[0].RelPath) != "src/hello.go" {
		t.Fatalf("expected ModifiedFiles to contain src/hello.go, got %+v", wOut.ModifiedFiles)
	}
	origTag := hashline.FileHash("package main\n\nfunc hello() string {\n\treturn \"hi\"\n}\n")
	if !strings.Contains(wOut.Text, "#"+origTag) {
		t.Errorf("expected write_file output to contain #%s, got: %s", origTag, wOut.Text)
	}
	return origTag
}

func assertStaleTagRejected(t *testing.T, h *testHarness, origTag string) {
	t.Helper()
	staleOut := h.call("write_file", map[string]any{
		"path":         "src/hello.go",
		"content":      "package main\n",
		"expected_tag": "0000",
	})
	if !staleOut.IsError || !strings.Contains(staleOut.Text, origTag) {
		t.Fatalf("expected stale expected_tag failure mentioning actual tag %s, got isErr=%v text=%s", origTag, staleOut.IsError, staleOut.Text)
	}
}

func assertMatchingTagWrite(t *testing.T, h *testHarness, origTag string) {
	t.Helper()
	okTagOut := h.call("write_file", map[string]any{
		"path":         "src/hello.go",
		"content":      "package main\n\nfunc hello() string {\n\treturn \"world\"\n}\n",
		"expected_tag": origTag,
	})
	if okTagOut.IsError {
		t.Fatalf("write_file with matching expected_tag failed: %s", okTagOut.Text)
	}
}

func assertGitPathsBlocked(t *testing.T, h *testHarness) {
	t.Helper()
	h.cfg.AllowShell = false
	gitCfgOut := h.call("write_file", map[string]any{
		"path":    ".git/config",
		"content": "[core]\n\tfsmonitor = true\n",
	})
	if !gitCfgOut.IsError {
		t.Fatalf("expected write_file to .git/config to fail when allowShell=false")
	}
	fio := newConfinedFileIOFor(h.ws, chatctx.DefaultID, false)
	if _, err := fio.WriteFileAtomic(".git/hooks/pre-commit", []byte("#!/bin/sh\n"), nil); err == nil {
		t.Errorf("confinedFileIO.WriteFileAtomic should block .git/hooks under allowShell=false")
	}
	if _, err := fio.RemoveFile(".git/config"); err == nil {
		t.Errorf("confinedFileIO.RemoveFile should block .git/config under allowShell=false")
	}
	if err := fio.RenameFile("src/hello.go", ".git/hooks/post-checkout"); err == nil {
		t.Errorf("confinedFileIO.RenameFile should block .git/hooks destination under allowShell=false")
	}
	if _, _, err := fio.ReadFile("../outside.txt"); err == nil {
		t.Errorf("confinedFileIO.ReadFile should reject path outside workspace")
	}
	h.cfg.AllowShell = true
}

func assertHashlineEdit(t *testing.T, h *testHarness) {
	t.Helper()
	rOut := h.call("read_file", map[string]any{"path": "src/hello.go"})
	if rOut.IsError || !strings.Contains(rOut.Text, "return \"world\"") {
		t.Fatalf("read_file failed: isErr=%v text=%s", rOut.IsError, rOut.Text)
	}
	curTag := hashline.FileHash("package main\n\nfunc hello() string {\n\treturn \"world\"\n}\n")
	patch := "[src/hello.go#" + curTag + "]\nPUT 4.=4:\n\treturn \"webjjonku\"\n"
	editOut := h.call("edit", map[string]any{"input": patch})
	if editOut.IsError {
		t.Fatalf("edit failed: %s", editOut.Text)
	}
	if len(editOut.ModifiedFiles) != 1 || !strings.Contains(editOut.ModifiedFiles[0].Content, "webjjonku") {
		t.Fatalf("edit ModifiedFiles missing updated content: %+v", editOut.ModifiedFiles)
	}
	badEditOut := h.call("edit", map[string]any{"input": "[src/hello.go#FFFF]\nPUT 4.=4:\n\treturn \"x\"\n"})
	if !badEditOut.IsError || badEditOut.Text == "edit failed" || !strings.Contains(strings.ToLower(badEditOut.Text), "tag") {
		t.Fatalf("expected detailed Hashline error message, got: %s", badEditOut.Text)
	}
}

func assertListDirectoryHidden(t *testing.T, h *testHarness) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.repo, ".env.sample"), []byte("KEY=sample\n"), 0o644); err != nil {
		t.Fatalf("write hidden file: %v", err)
	}
	ldNoHidden := h.call("list_directory", map[string]any{"include_hidden": false})
	if ldNoHidden.IsError || strings.Contains(ldNoHidden.Text, ".env.sample") {
		t.Fatalf("list_directory without include_hidden should hide .env.sample: %s", ldNoHidden.Text)
	}
	ldHidden := h.call("list_directory", map[string]any{"include_hidden": true})
	if ldHidden.IsError || !strings.Contains(ldHidden.Text, ".env.sample") {
		t.Fatalf("list_directory with include_hidden=true should show .env.sample: %s", ldHidden.Text)
	}
}

func assertTreeGlobGrepBatch(t *testing.T, h *testHarness) {
	t.Helper()
	treeOut := h.call("tree", map[string]any{"depth": 3})
	if treeOut.IsError || !strings.Contains(treeOut.Text, "hello.go") {
		t.Fatalf("tree failed: %s", treeOut.Text)
	}
	globOut := h.call("glob", map[string]any{"pattern": "**/*.go"})
	if globOut.IsError || !strings.Contains(globOut.Text, "hello.go") {
		t.Fatalf("glob failed: %s", globOut.Text)
	}
	grepOut := h.call("grep", map[string]any{"pattern": "webjjonku"})
	if grepOut.IsError || !strings.Contains(grepOut.Text, "hello.go") {
		t.Fatalf("grep failed: %s", grepOut.Text)
	}
	batchOut := h.call("batch_read", map[string]any{
		"requests": []map[string]any{
			{"kind": "read", "path": "src/hello.go:1-5", "force": true},
			{"kind": "grep", "pattern": "webjjonku", "limit": 10},
			{"kind": "glob", "pattern": "**/*.go", "limit": 10},
		},
	})
	if batchOut.IsError || !strings.Contains(batchOut.Text, "webjjonku") || !strings.Contains(batchOut.Text, "hello.go") {
		t.Fatalf("batch_read failed: isErr=%v text=%s", batchOut.IsError, batchOut.Text)
	}
}

func assertBrokenDiagnosticsMove(t *testing.T, h *testHarness) {
	t.Helper()
	brokenOut := h.call("write_file", map[string]any{
		"path":    "src/broken.go",
		"content": "package main\n\nfunc broken( {\n}\n",
	})
	if brokenOut.IsError {
		t.Fatalf("write_file broken.go failed: %s", brokenOut.Text)
	}
	if !strings.Contains(brokenOut.Text, "<lsp_diagnostics>") {
		t.Errorf("expected inline Go syntax diagnostic in write_file output, got:\n%s", brokenOut.Text)
	}
	mvTag := hashline.FileHash("package main\n\nfunc broken( {\n}\n")
	mvOut := h.call("edit", map[string]any{"input": "[src/broken.go#" + mvTag + "]\nMV src/moved.go\n"})
	if mvOut.IsError {
		t.Fatalf("edit MV failed: %s", mvOut.Text)
	}
	if _, err := os.Stat(filepath.Join(h.repo, "src", "moved.go")); err != nil {
		t.Fatalf("expected moved file src/moved.go to exist: %v", err)
	}
	remOut := h.call("edit", map[string]any{"input": "[src/moved.go#" + mvTag + "]\nREM\n"})
	if remOut.IsError {
		t.Fatalf("edit REM failed: %s", remOut.Text)
	}
	if _, err := os.Stat(filepath.Join(h.repo, "src", "moved.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected src/moved.go to be removed, stat err=%v", err)
	}
}

func TestFSToolsConfinementAndHashlineEdit(t *testing.T) {
	h := newTestHarness(t, true)
	origTag := writeHelloFixture(t, h)
	assertStaleTagRejected(t, h, origTag)
	assertMatchingTagWrite(t, h, origTag)
	assertGitPathsBlocked(t, h)
	assertHashlineEdit(t, h)
	assertListDirectoryHidden(t, h)
	assertTreeGlobGrepBatch(t, h)
	assertBrokenDiagnosticsMove(t, h)
}

func TestLSPPartialWriteRefreshesOnlySurvivingFiles(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t, false)
	const chat = "c_partialedit1"
	ctx := chatctx.WithID(t.Context(), chat)
	path := filepath.Join(h.repo, "edited.go")
	missing := filepath.Join(h.repo, "missing.go")
	before := h.edits.RecordSnapshotFor(chat, path, "package old\n", nil)
	const current = "package current\n"
	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	invalidated := make(map[string]bool)
	h.deps.InvalidateReadCache = func(path string) { invalidated[path] = true }
	meta := LSPLiveMeta{RootPath: h.repo, Applied: []string{"edited.go", "missing.go"}}
	out := ToolOutcome{IsError: true, Text: "rollback failed", LiveMeta: meta}
	recordLSPWrites(ctx, h.deps, meta, &out)
	if !invalidated[path] || !invalidated[missing] || len(invalidated) != 2 {
		t.Fatalf("stale read cache after partial write: %v", invalidated)
	}
	if len(out.ModifiedFiles) != 1 || out.ModifiedFiles[0].Content != current || len(out.Warnings) != 1 {
		t.Fatalf("expected the surviving content and a missing-file warning: %+v", out)
	}
	if len(out.Diffs) != 1 || out.Diffs[0].OldTag != before || out.Diffs[0].NewTag != hashline.FileHash(current) {
		t.Fatalf("diff should describe what is on disk: %+v", out.Diffs)
	}
	snap, ok := h.edits.ByHashFor(chat, path, hashline.FileHash(current))
	if !ok || snap.SeenLines == nil {
		t.Fatal("a failed edit must retain a restricted snapshot")
	}
	if _, seen := snap.SeenLines[1]; seen {
		t.Fatal("an undisplayed line became editable after a failed edit")
	}
}

func TestLSPToolEndToEnd(t *testing.T) {
	h := newTestHarness(t, false)
	if err := os.WriteFile(filepath.Join(h.repo, "bad.go"), []byte("package main\nfunc x( {}\n"), 0o644); err != nil {
		t.Fatalf("write bad.go: %v", err)
	}

	diagOut := h.call("lsp", map[string]any{"action": "diagnostics", "path": "bad.go"})
	if diagOut.IsError {
		t.Fatalf("lsp diagnostics failed: %s", diagOut.Text)
	}
	if !strings.Contains(diagOut.Text, "bad.go:2:") || !strings.Contains(diagOut.Text, "[error]") {
		t.Errorf("missing line 2 syntax error from the Go parser: %s", diagOut.Text)
	}

	// Path outside workspace rejected
	if err := os.WriteFile(filepath.Join(h.base, "outside.go"), []byte("package outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	escOut := h.call("lsp", map[string]any{"action": "diagnostics", "path": "../outside.go"})
	if !escOut.IsError || !strings.Contains(escOut.Text, workspace.ErrOutsideWorkspace.Error()) {
		t.Errorf("expected lsp to reject path outside workspace")
	}

	// apply=true rejected when allowWrite=false
	h.cfg.AllowWrite = false
	renameOut := h.call("lsp", map[string]any{
		"action":   "rename",
		"path":     "bad.go",
		"line":     2,
		"symbol":   "x",
		"new_name": "y",
		"apply":    true,
	})
	if !renameOut.IsError || !strings.Contains(renameOut.Text, "allowWrite") {
		t.Errorf("expected lsp rename apply=true to fail under allowWrite=false, got isErr=%v text=%s", renameOut.IsError, renameOut.Text)
	}
	h.cfg.AllowWrite = true
}

func assertFastExec(t *testing.T, h *testHarness) {
	t.Helper()
	execOut := h.call("exec_command", map[string]any{"cmd": "echo hello-tools"})
	if execOut.IsError {
		t.Fatalf("exec_command failed: %s", execOut.Text)
	}
	if !strings.Contains(execOut.Text, "exit_code=0") || !strings.Contains(execOut.Text, "hello-tools") {
		t.Errorf("unexpected exec_command output: %s", execOut.Text)
	}
}

func assertExecRejections(t *testing.T, h *testHarness) {
	t.Helper()
	badDir := h.call("exec_command", map[string]any{"cmd": "echo hi", "workdir": ".."})
	if !badDir.IsError {
		t.Errorf("expected exec_command to reject workdir outside workspace")
	}
	missOut := h.call("write_stdin", map[string]any{"session_id": 99999})
	if !missOut.IsError || !strings.Contains(missOut.Text, "not found") {
		t.Errorf("expected write_stdin ErrSessionNotFound hint, got isErr=%v text=%s", missOut.IsError, missOut.Text)
	}
}

func assertInteractiveExec(t *testing.T, h *testHarness) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	longOut := h.call("exec_command", map[string]any{
		"cmd":           "read line && echo got:$line",
		"yield_time_ms": 250,
	})
	if longOut.IsError || !strings.Contains(longOut.Text, "session_id=") {
		t.Fatalf("expected interactive exec_command to yield session_id, got isErr=%v text=%s", longOut.IsError, longOut.Text)
	}
	if !strings.Contains(longOut.Text, "[Watchdog reminder:") {
		t.Errorf("expected watchdog reminder on long-running exec_command by default, got: %s", longOut.Text)
	}
	execRes, ok := longOut.Structured.(execmgr.ExecResult)
	if !ok || execRes.SessionID <= 0 {
		t.Fatalf("expected structured ExecResult with SessionID > 0, got %+v", longOut.Structured)
	}
	hintOut := h.call("write_stdin", map[string]any{"session_id": 99999})
	if !hintOut.IsError || !strings.Contains(hintOut.Text, "active session_ids:") {
		t.Errorf("expected active session_ids hint while session running, got: %s", hintOut.Text)
	}
	inOut := h.call("write_stdin", map[string]any{
		"session_id":    execRes.SessionID,
		"chars":         "ping\n",
		"yield_time_ms": 2000,
	})
	if inOut.IsError || !strings.Contains(inOut.Text, "got:ping") || !strings.Contains(inOut.Text, "exit_code=0") {
		t.Fatalf("write_stdin failed: isErr=%v text=%s", inOut.IsError, inOut.Text)
	}
}

func assertExecWatchdogDisabled(t *testing.T, h *testHarness) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	h.cfg.WatchdogReminder = false
	noWdOut := h.call("exec_command", map[string]any{
		"cmd":           "read line",
		"yield_time_ms": 200,
	})
	if noWdOut.IsError || !strings.Contains(noWdOut.Text, "session_id=") {
		t.Fatalf("expected interactive exec_command with WatchdogReminder=false to yield session_id, got isErr=%v text=%s", noWdOut.IsError, noWdOut.Text)
	}
	if strings.Contains(noWdOut.Text, "[Watchdog reminder:") {
		t.Errorf("expected no watchdog reminder when WatchdogReminder=false, got: %s", noWdOut.Text)
	}
	if noWdRes, ok := noWdOut.Structured.(execmgr.ExecResult); ok && noWdRes.SessionID > 0 {
		_ = h.call("write_stdin", map[string]any{"session_id": noWdRes.SessionID, "force_kill": true})
	}
	h.cfg.WatchdogReminder = true
}

func assertShellDisabledExec(t *testing.T, h *testHarness) {
	t.Helper()
	h.cfg.AllowShell = false
	if out := h.call("exec_command", map[string]any{"cmd": "echo no"}); !out.IsError {
		t.Errorf("expected exec_command to fail when allowShell=false")
	}
	if out := h.call("write_stdin", map[string]any{"session_id": 1}); !out.IsError {
		t.Errorf("expected write_stdin to fail when allowShell=false")
	}
	h.cfg.AllowShell = true
}

func TestExecToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, false)
	assertFastExec(t, h)
	assertExecRejections(t, h)
	assertInteractiveExec(t, h)
	assertExecWatchdogDisabled(t, h)
	assertShellDisabledExec(t, h)
}

func assertGitStatusAndDiff(t *testing.T, h *testHarness) {
	t.Helper()
	wOut := h.call("write_file", map[string]any{"path": "notes.txt", "content": "line 1\nline 2\n"})
	if wOut.IsError {
		t.Fatalf("write_file: %s", wOut.Text)
	}
	stOut := h.call("git_status", nil)
	if stOut.IsError || !strings.Contains(stOut.Text, "notes.txt") {
		t.Fatalf("git_status failed: isErr=%v text=%s", stOut.IsError, stOut.Text)
	}
	diff1 := h.call("show_diff", map[string]any{"since": "last_diff", "advance": false, "include_patch": true})
	if diff1.IsError || !strings.Contains(diff1.Text, "notes.txt") {
		t.Fatalf("show_diff (advance=false) failed: isErr=%v text=%s", diff1.IsError, diff1.Text)
	}
	diff2 := h.call("show_diff", map[string]any{"since": "last_diff", "advance": true, "include_patch": false})
	if diff2.IsError || !strings.Contains(diff2.Text, "notes.txt") {
		t.Fatalf("show_diff (advance=true, include_patch=false) failed: isErr=%v text=%s", diff2.IsError, diff2.Text)
	}
}

func assertGitCommitAndLog(t *testing.T, h *testHarness) {
	t.Helper()
	commitOut := h.call("git_commit", map[string]any{
		"message": "add notes",
		"paths":   []string{"notes.txt"},
	})
	if commitOut.IsError {
		t.Fatalf("git_commit failed: %s", commitOut.Text)
	}
	logOneline := h.call("git_log", map[string]any{"count": 2})
	if logOneline.IsError || !strings.Contains(logOneline.Text, "add notes") {
		t.Fatalf("git_log default failed: isErr=%v text=%s", logOneline.IsError, logOneline.Text)
	}
	logFull := h.call("git_log", map[string]any{"count": 2, "oneline": false})
	if logFull.IsError || !strings.Contains(logFull.Text, "Author:") {
		t.Fatalf("git_log oneline=false should include full commit header, got: %s", logFull.Text)
	}
}

func assertGitPushGating(t *testing.T, h *testHarness) {
	t.Helper()
	h.cfg.Git.AllowPush = false
	pushDenied := h.call("git_push", map[string]any{"remote": "origin", "branch": "main"})
	if !pushDenied.IsError || !strings.Contains(pushDenied.Text, "allowPush") {
		t.Fatalf("expected git_push to be denied when git.allowPush=false, got isErr=%v text=%s", pushDenied.IsError, pushDenied.Text)
	}
	h.cfg.Git.AllowPush = true
	pushNoRemote := h.call("git_push", map[string]any{"remote": "origin", "branch": "main"})
	if !pushNoRemote.IsError {
		t.Fatalf("expected git_push without remote to return error")
	}
}

func TestGitToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, true)
	if err := h.checkpoints.EnsureProjectOpen(context.Background(), h.repo); err != nil {
		t.Fatalf("EnsureProjectOpen: %v", err)
	}
	assertGitStatusAndDiff(t, h)
	assertGitCommitAndLog(t, h)
	assertGitPushGating(t, h)
}

func assertMemoryLifecycle(t *testing.T, h *testHarness) {
	t.Helper()
	if out := h.call("remember", map[string]any{"key": "arch", "value": "pure go"}); out.IsError {
		t.Fatalf("remember failed: %s", out.Text)
	}
	if out := h.call("update_memory_note", map[string]any{"key": "arch", "value": "pure go cgo=0"}); out.IsError {
		t.Fatalf("update_memory_note failed: %s", out.Text)
	}
	recallOut := h.call("recall", nil)
	if recallOut.IsError || !strings.Contains(recallOut.Text, "pure go cgo=0") {
		t.Fatalf("recall failed: isErr=%v text=%s", recallOut.IsError, recallOut.Text)
	}
	if out := h.call("forget_memory_note", map[string]any{"key": "arch"}); out.IsError {
		t.Fatalf("forget_memory_note failed: %s", out.Text)
	}
}

func assertPlanValidation(t *testing.T, h *testHarness) {
	t.Helper()
	badPlan := h.call("update_plan", map[string]any{
		"plan": []map[string]any{
			{"step": "s1", "status": "in_progress"},
			{"step": "s2", "status": "in_progress"},
		},
	})
	if !badPlan.IsError {
		t.Fatalf("expected update_plan with 2 in_progress steps to fail")
	}
}

func assertPlanWatchdog(t *testing.T, h *testHarness) {
	t.Helper()
	planOut := h.call("update_plan", map[string]any{
		"explanation": "milestone 5",
		"plan": []map[string]any{
			{"step": "audit tools", "status": "completed"},
			{"step": "run tests", "status": "in_progress"},
		},
	})
	if planOut.IsError || !strings.Contains(planOut.Text, "run tests") {
		t.Fatalf("update_plan failed: isErr=%v text=%s", planOut.IsError, planOut.Text)
	}
	if !strings.Contains(planOut.Text, "[Watchdog reminder:") || !strings.Contains(planOut.Text, "with your chat_id.") {
		t.Errorf("expected watchdog reminder with generic chat_id hint when omitted, got: %s", planOut.Text)
	}
}

func assertPlanExplicitChat(t *testing.T, h *testHarness) {
	t.Helper()
	explicitRaw, _ := json.Marshal(map[string]any{
		"plan": []map[string]any{{"step": "run tests", "status": "in_progress"}},
	})
	explicitPlan := h.toolMap["update_plan"].Handler(chatctx.WithID(context.Background(), "c_explicit99"), explicitRaw)
	if explicitPlan.IsError || !strings.Contains(explicitPlan.Text, "with chat_id=c_explicit99.") {
		t.Errorf("expected explicit chat_id in watchdog reminder, got isErr=%v text=%s", explicitPlan.IsError, explicitPlan.Text)
	}
}

func assertPlanCompletionWatchdog(t *testing.T, h *testHarness) {
	t.Helper()
	donePlan := h.call("update_plan", map[string]any{
		"explanation": "all done",
		"plan": []map[string]any{
			{"step": "audit tools", "status": "completed"},
			{"step": "run tests", "status": "completed"},
		},
	})
	if donePlan.IsError || strings.Contains(donePlan.Text, "[Watchdog reminder:") {
		t.Errorf("expected no watchdog reminder when all plan steps are completed, got isErr=%v text=%s", donePlan.IsError, donePlan.Text)
	}
	h.cfg.WatchdogReminder = false
	noWdPlan := h.call("update_plan", map[string]any{
		"explanation": "no watchdog",
		"plan": []map[string]any{
			{"step": "run tests", "status": "in_progress"},
		},
	})
	if noWdPlan.IsError || strings.Contains(noWdPlan.Text, "[Watchdog reminder:") {
		t.Errorf("expected no watchdog reminder when WatchdogReminder=false, got isErr=%v text=%s", noWdPlan.IsError, noWdPlan.Text)
	}
	h.cfg.WatchdogReminder = true
}

func assertHandoffWithFrames(t *testing.T, h *testHarness) {
	t.Helper()
	if _, err := h.artifacts.Spill("test-session", []byte("build log line\n")); err != nil {
		t.Fatalf("spill artifact: %v", err)
	}
	h.guard.RecordFileRead("README.md")
	h.guard.RecordFileWrite("main.go")
	handoffOut := h.call("session_handoff", map[string]any{
		"goal":             "Complete M5 tool hardening",
		"constraints":      "Pure Go CGO_ENABLED=0",
		"key_decisions":    "Use os.Root atomic writes",
		"next_steps":       "Run full verification",
		"save_snap_frames": true,
	})
	if handoffOut.IsError {
		t.Fatalf("session_handoff failed: %s", handoffOut.Text)
	}
	for _, want := range []string{"## Goal", "Complete M5 tool hardening", "artifact://1", "SnapCompact PNG frame", h.snapDir} {
		if !strings.Contains(handoffOut.Text, want) {
			t.Errorf("session_handoff output missing %q:\n%s", want, handoffOut.Text)
		}
	}
	entries, err := os.ReadDir(h.snapDir)
	if err != nil {
		t.Fatalf("readdir snapDir: %v", err)
	}
	pngCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".png") {
			pngCount++
		}
	}
	if pngCount == 0 {
		t.Errorf("expected session_handoff(save_snap_frames=true) to write at least 1 PNG frame")
	}
}

func TestMemoryAndHandoffToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, true)
	assertMemoryLifecycle(t, h)
	assertPlanValidation(t, h)
	assertPlanWatchdog(t, h)
	assertPlanExplicitChat(t, h)
	assertPlanCompletionWatchdog(t, h)
	assertHandoffWithFrames(t, h)
}

func TestSkillsToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, false)

	listOut := h.call("skills_list", nil)
	if listOut.IsError || !strings.Contains(listOut.Text, "codebase-explore") {
		t.Fatalf("skills_list failed: isErr=%v text=%s", listOut.IsError, listOut.Text)
	}

	readOut := h.call("skills_read", map[string]any{"name": "codebase-explore"})
	if readOut.IsError || len(readOut.Text) == 0 {
		t.Fatalf("skills_read failed: isErr=%v text=%s", readOut.IsError, readOut.Text)
	}

	missingOut := h.call("skills_read", map[string]any{"name": "nonexistent-skill-xyz"})
	if !missingOut.IsError || !strings.Contains(missingOut.Text, "available skills:") || !strings.Contains(missingOut.Text, "codebase-explore") {
		t.Fatalf("expected skills_read ErrSkillNotFound to list available skills, got isErr=%v text=%s", missingOut.IsError, missingOut.Text)
	}
}

func assertClockTool(t *testing.T, h *testHarness) {
	t.Helper()
	clockOut := h.call("clock_curr_time", nil)
	if clockOut.IsError || !strings.Contains(clockOut.Text, "2026-11-27T12:00:00Z") {
		t.Fatalf("clock_curr_time failed: isErr=%v text=%s", clockOut.IsError, clockOut.Text)
	}
}

func assertViewImageTool(t *testing.T, h *testHarness) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 128))
	for y := range 128 {
		for x := range 256 {
			img.Set(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.repo, "sample.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write sample.png: %v", err)
	}
	viewOut := h.call("view_image", map[string]any{"path": "sample.png", "max_dim": 128})
	if viewOut.IsError {
		t.Fatalf("view_image failed: %s", viewOut.Text)
	}
	if len(viewOut.Images) != 1 || viewOut.Images[0].MIMEType != "image/png" {
		t.Fatalf("expected 1 PNG ImageContent, got %+v", viewOut.Images)
	}
	if !strings.Contains(viewOut.Text, "output=128x64") || !strings.Contains(viewOut.Text, "resized=true") {
		t.Errorf("expected view_image to resize 256x128 -> 128x64, got: %s", viewOut.Text)
	}
}

func preparePackSources(t *testing.T, h *testHarness) string {
	t.Helper()
	var bigContent strings.Builder
	for range 450 {
		bigContent.WriteString("func exampleFunctionNumber")
		bigContent.WriteString(strings.Repeat("AlphaBeta", 4))
		bigContent.WriteString("() { /* implementation detail */ }\n")
	}
	if err := os.WriteFile(filepath.Join(h.repo, "big.go"), []byte(bigContent.String()), 0o644); err != nil {
		t.Fatalf("write big.go: %v", err)
	}
	artRef, err := h.artifacts.Spill("pack-test", []byte("artifact log entry with token wja_abcdefghijklmnopqrstuvwxyz123456\n"))
	if err != nil {
		t.Fatalf("spill artifact: %v", err)
	}
	if out := h.call("session_handoff", map[string]any{"goal": "pack test handoff"}); out.IsError {
		t.Fatalf("session_handoff for pack test failed: %s", out.Text)
	}
	return artRef.URI
}

func assertPackDefaultMode(t *testing.T, h *testHarness, artURI string) {
	t.Helper()
	packDefault := h.call("pack_to_frames", map[string]any{
		"sources": []map[string]any{
			{"kind": "file", "target": "big.go"},
			{"kind": "artifact", "target": artURI},
			{"kind": "diff", "target": "git_head"},
			{"kind": "handoff", "target": "latest"},
		},
		"frame_size": 1024,
	})
	if packDefault.IsError {
		t.Fatalf("pack_to_frames default mcp_image failed: %s", packDefault.Text)
	}
	if len(packDefault.Images) == 0 {
		t.Errorf("default mcp_image mode must emit ImageContent")
	}
	if !strings.Contains(packDefault.Text, h.snapDir) {
		t.Errorf("expected saved frame path in pack_to_frames output:\n%s", packDefault.Text)
	}
}

func assertPackFileOnlyMode(t *testing.T, h *testHarness) {
	t.Helper()
	packFileOnly := h.call("pack_to_frames", map[string]any{
		"sources": []map[string]any{{"kind": "file", "target": "big.go"}},
		"mode":    "file_only",
	})
	if packFileOnly.IsError {
		t.Fatalf("pack_to_frames file_only failed: %s", packFileOnly.Text)
	}
	if len(packFileOnly.Images) != 0 {
		t.Errorf("file_only mode must NOT emit ImageContent, got %d images", len(packFileOnly.Images))
	}
}

func assertPackDisabledModes(t *testing.T, h *testHarness) {
	t.Helper()
	h.cfg.SnapCompact.Enabled = false
	packDisabledImg := h.call("pack_to_frames", map[string]any{
		"sources": []map[string]any{{"kind": "file", "target": "big.go"}},
		"mode":    "mcp_image",
	})
	if packDisabledImg.IsError {
		t.Fatalf("pack_to_frames mcp_image (disabled) failed: %s", packDisabledImg.Text)
	}
	if len(packDisabledImg.Images) != 0 {
		t.Errorf("mcp_image must NOT emit ImageContent when cfg.SnapCompact.Enabled is false")
	}
	h.cfg.SnapCompact.Enabled = true
	h.cfg.SnapCompact.Mode = config.SnapModeFileOnly
	packCfgFileOnly := h.call("pack_to_frames", map[string]any{
		"sources": []map[string]any{{"kind": "file", "target": "big.go"}},
	})
	if packCfgFileOnly.IsError {
		t.Fatalf("pack_to_frames omitted mode (cfg=file_only) failed: %s", packCfgFileOnly.Text)
	}
	if len(packCfgFileOnly.Images) != 0 {
		t.Errorf("expected no ImageContent when cfg.SnapCompact.Mode=file_only, got %d", len(packCfgFileOnly.Images))
	}
	h.cfg.SnapCompact.Mode = config.SnapModeMCPImage
}

func TestMediaToolsEndToEnd(t *testing.T) {
	h := newTestHarness(t, true)
	if err := h.checkpoints.EnsureProjectOpen(context.Background(), h.repo); err != nil {
		t.Fatalf("EnsureProjectOpen: %v", err)
	}
	assertClockTool(t, h)
	assertViewImageTool(t, h)
	artURI := preparePackSources(t, h)
	assertPackDefaultMode(t, h, artURI)
	assertPackFileOnlyMode(t, h)
	assertPackDisabledModes(t, h)
}

func TestSaveSnapFramesAtomicUniqueFilenames(t *testing.T) {
	snapDir := t.TempDir()
	// snapcompact.Frame.Index is 0-based (0, 1, 2). Each frame must write a unique 1-based file.
	frames := []snapcompact.Frame{
		{Index: 0, Width: 100, Height: 100, PNG: []byte("frame-zero-png-bytes")},
		{Index: 1, Width: 100, Height: 100, PNG: []byte("frame-one-png-bytes")},
		{Index: 2, Width: 100, Height: 100, PNG: []byte("frame-two-png-bytes")},
	}
	names, err := saveSnapFramesAtomic(snapDir, "pack-test", frames)
	if err != nil {
		t.Fatalf("saveSnapFramesAtomic: %v", err)
	}
	wantNames := []string{
		"pack-test-frame-001.png",
		"pack-test-frame-002.png",
		"pack-test-frame-003.png",
	}
	if len(names) != len(wantNames) {
		t.Fatalf("got %d names, want %d: %v", len(names), len(wantNames), names)
	}
	for i, wantName := range wantNames {
		if names[i] != wantName {
			t.Errorf("names[%d] = %q, want %q", i, names[i], wantName)
		}
		gotBytes, err := os.ReadFile(filepath.Join(snapDir, wantName))
		if err != nil {
			t.Fatalf("read %s: %v", wantName, err)
		}
		if !bytes.Equal(gotBytes, frames[i].PNG) {
			t.Errorf("%s content = %q, want %q", wantName, string(gotBytes), string(frames[i].PNG))
		}
	}
}
