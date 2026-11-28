package prompt

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/skills"
)

const (
	// ProjectDocMaxBytes is the UTF-8 rune-safe maximum byte size for a loaded project doc.
	ProjectDocMaxBytes = 32 * 1024
	// ProjectDocSeparator marks the start of the highest-precedence project doc layer.
	ProjectDocSeparator = "--- project-doc ---"
)

var projectDocCandidates = []string{
	"AGENTS.override.md",
	"AGENTS.md",
	"GEMINI.md",
	"CLAUDE.md",
}

// ProjectDoc represents the project instruction document loaded from the active workspace root.
type ProjectDoc struct {
	Found         bool
	Filename      string
	Content       string
	Truncated     bool
	OriginalBytes int
}

// EnvironmentInfo describes the active runtime environment rendered in ## Environment.
type EnvironmentInfo struct {
	ActiveCWD          string
	Roots              []string
	OS                 string
	Arch               string
	ShellBinary        string
	ShellType          string
	ShellSyntaxHint    string
	AllowWrite         bool
	AllowShell         bool
	GitAllowPush       bool
	ShieldSecrets      bool
	ActiveExecSessions int
	ActiveLSPServers   []string
}

// PlanStep describes one checklist item in ## Saved State.
type PlanStep struct {
	Step   string
	Status string // "pending", "in_progress", or "completed"
}

// SavedState holds persisted plan and memory notes for ## Saved State.
type SavedState struct {
	Plan  []PlanStep
	Notes map[string]string
}

// SkillEntry describes one skill entry for ## Skills in the agent brief.
type SkillEntry struct {
	Name                    string
	Scope                   string
	Description             string
	AllowImplicitInvocation bool
}

// BriefInput provides all inputs needed to assemble the 5-layer agent brief.
type BriefInput struct {
	ForceReadOnlyAnnotations bool
	Environment              EnvironmentInfo
	SavedState               SavedState
	Skills                   []SkillEntry
	ProjectDoc               ProjectDoc
}

// InitializeInstructions returns the telegraphic MCP initialize.instructions text.
func InitializeInstructions(forceReadOnly bool) string {
	base := `Connected to ` + "`webjjonku`" + ` (local Pure Go coding MCP server on the user's machine). Paths are relative to active project root (use ` + "`<alias>/<path>`" + ` for other attached mounts).

<protocol>
1. Start: Call ` + "`get_agent_brief`" + ` once per session (and after workspace switch or context compaction). Rules after ` + "`--- project-doc ---`" + ` outrank everything.
2. Explore: Prefer ` + "`batch_read`" + `, ` + "`tree`" + `, ` + "`glob`" + `, ` + "`grep`" + `, ` + "`read_file`" + `, ` + "`lsp`" + ` over shell. ` + "`read_file`" + ` supports ` + "`path:A-B`" + `, ` + "`:-N`" + `, ` + "`:A-B,C-D`" + `, ` + "`:raw`" + `, ` + "`artifact://N:A-B`" + `.
3. Edit: Existing files MUST use ` + "`edit`" + ` (Hashline v2): start each section with ` + "`[PATH#4HEX]`" + ` from latest ` + "`read_file`" + `, ` + "`grep`" + `, or ` + "`edit`" + `, or ` + "`[PATH#NEW]`" + ` with ` + "`PUT >$:`" + ` / ` + "`PUT >$ @name`" + ` to create new files in the same transaction; use ` + "`PUT N.=M:`" + `, ` + "`PUT N*:`" + `, ` + "`PUT <N:`" + `, ` + "`PUT >N:`" + `, ` + "`PUT >$:`" + ` with a leading ` + "`+`" + ` on every payload line (blank line is bare ` + "`+`" + `; never send unified-diff ` + "`-`" + ` or context lines), or bodyless ` + "`CUT`" + `/` + "`PUT ... @name`" + `/` + "`REM`" + `/` + "`MV`" + `. Keep secret placeholders (` + "`{{secret:builtin...:N}}`" + `) verbatim when editing config files (restored safely on ` + "`edit`" + `/` + "`write_file`" + ` only; never unmasked in ` + "`exec_command`" + `). Full rewrites use ` + "`write_file`" + `. Batch non-overlapping edits per call; NEVER re-read just to confirm an edit (use returned ` + "`#NEWTAG`" + ` + inline LSP diagnostics).
4. Exec: Use ` + "`exec_command`" + ` for builds/tests (pass optional ` + "`workspace`" + ` alias on multi-mount hubs). If ` + "`session_id`" + ` returns (>25s), poll/send input/Ctrl-C (` + "`\\u0003`" + `) via ` + "`write_stdin`" + `; NEVER restart the same command. Large outputs spill losslessly to ` + "`artifact://N`" + `.
5. Hygiene: Preserve unrelated user changes in dirty git trees. Never repeat an identical failed call twice: pivot strategy. Use ` + "`update_plan`" + `/` + "`remember`" + `/` + "`session_handoff`" + ` across long tasks.
6. Skills: Match task -> load full body via ` + "`skills_read`" + ` before acting (load ` + "`hashline-edit-verify`" + ` if unsure about Hashline v2 syntax).
</protocol>`

	if forceReadOnly {
		return base + "\n\nNote: Write and exec tools are advertised with read-only annotations for host compatibility; actual permissions follow `get_agent_brief` `## Environment`."
	}
	return base
}

// LoadProjectDoc loads the highest-precedence project instruction file from workspaceRoot only.
// It never walks ancestor directories above workspaceRoot and uses os.OpenRoot to reject escaping symlinks.
func LoadProjectDoc(workspaceRoot string) (ProjectDoc, error) {
	ws := strings.TrimSpace(workspaceRoot)
	if ws == "" {
		return ProjectDoc{}, nil
	}

	fi, err := os.Stat(ws)
	if err != nil {
		if os.IsNotExist(err) {
			return ProjectDoc{}, nil
		}
		return ProjectDoc{}, fmt.Errorf("stat workspace root %q: %w", ws, err)
	}
	if !fi.IsDir() {
		return ProjectDoc{}, fmt.Errorf("workspace root %q is not a directory", ws)
	}

	root, err := os.OpenRoot(ws)
	if err != nil {
		return ProjectDoc{}, fmt.Errorf("open workspace root %q: %w", ws, err)
	}
	defer func() { _ = root.Close() }()

	for _, name := range projectDocCandidates {
		doc, ok, err := readCandidateProjectDoc(root, name)
		if err != nil {
			return ProjectDoc{}, err
		}
		if ok {
			return doc, nil
		}
	}
	return ProjectDoc{}, nil
}

func readCandidateProjectDoc(root *os.Root, name string) (ProjectDoc, bool, error) {
	// Stat before Open so FIFOs, devices, sockets, and directories are skipped without blocking on open(2).
	preInfo, err := root.Stat(name)
	if err != nil {
		// Missing files and escaping symlinks rejected by os.Root are skipped.
		return ProjectDoc{}, false, nil
	}
	if preInfo.IsDir() || !preInfo.Mode().IsRegular() {
		return ProjectDoc{}, false, nil
	}

	f, err := root.Open(name)
	if err != nil {
		return ProjectDoc{}, false, nil
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ProjectDoc{}, false, fmt.Errorf("stat project doc %q: %w", name, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return ProjectDoc{}, false, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, ProjectDocMaxBytes+1))
	if err != nil {
		return ProjectDoc{}, false, fmt.Errorf("read project doc %q: %w", name, err)
	}

	if len(data) <= ProjectDocMaxBytes {
		return ProjectDoc{
			Found:         true,
			Filename:      name,
			Content:       string(data),
			Truncated:     false,
			OriginalBytes: len(data),
		}, true, nil
	}

	origBytes := int(info.Size())
	if origBytes < len(data) {
		origBytes = len(data)
	}
	return ProjectDoc{
		Found:         true,
		Filename:      name,
		Content:       truncateUTF8(string(data[:ProjectDocMaxBytes+1]), ProjectDocMaxBytes),
		Truncated:     true,
		OriginalBytes: origBytes,
	}, true, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// SkillEntriesFromCatalog converts a discovered skills catalog into brief entries.
func SkillEntriesFromCatalog(cat *skills.Catalog) []SkillEntry {
	if cat == nil || len(cat.Skills) == 0 {
		return nil
	}
	entries := make([]SkillEntry, len(cat.Skills))
	for i, sk := range cat.Skills {
		desc := sk.Description
		if sk.ShortDescription != "" {
			desc = sk.ShortDescription
		}
		entries[i] = SkillEntry{
			Name:                    sk.Name,
			Scope:                   string(sk.Scope),
			Description:             desc,
			AllowImplicitInvocation: sk.AllowImplicitInvocation,
		}
	}
	return entries
}

// BuildAgentBrief assembles the 5-layer brief for get_agent_brief.
func BuildAgentBrief(input BriefInput) string {
	var sections []string

	// Layer 1: Coding Agent Discipline.
	sections = append(sections, renderDisciplineLayer(input.ForceReadOnlyAnnotations, input.Environment))

	// Layer 2: ## Environment.
	sections = append(sections, renderEnvironmentLayer(input.Environment))

	// Layer 3: ## Saved State (omitted if neither plan nor notes exist).
	if saved := renderSavedStateLayer(input.SavedState); saved != "" {
		sections = append(sections, saved)
	}

	// Layer 4: ## Skills (omitted if no implicit-invocation skills exist).
	if sk := renderSkillsLayer(input.Skills); sk != "" {
		sections = append(sections, sk)
	}

	// Layer 5: --- project-doc --- (omitted if not found).
	if input.ProjectDoc.Found {
		sections = append(sections, renderProjectDocLayer(input.ProjectDoc))
	}

	return strings.Join(sections, "\n\n")
}

func renderDisciplineLayer(forceReadOnly bool, env EnvironmentInfo) string {
	var b strings.Builder
	b.WriteString("## Coding Agent Discipline\n")
	b.WriteString("- Ground truth: You are operating on the user's real local filesystem via `webjjonku`. All paths are relative to the active project root.\n")
	b.WriteString("- Search before edit: Prefer `batch_read`, `tree`, `glob`, `grep`, `read_file`, and `lsp` over shell commands. Use `read_file` selectors (`:A-B`, `:-N`, `:A-B,C-D`, `:raw`, `artifact://N:A-B`) to read only what you need.\n")
	b.WriteString("- Hashline v2 edits: Modify existing files with `edit` using `[PATH#4HEX]` from the latest `read_file`, `grep`, or `edit` output, and create new files in the same transaction with `[PATH#NEW]` plus `PUT >$:` or `PUT >$ @name`; use `write_file` for standalone new files or intentional full rewrites. Inside each `[PATH#4HEX]` section, all line numbers use that snapshot's 1-based lines: use `PUT N.=M:` (replace lines N..M), `PUT N*:` (replace syntactic block at N), `PUT <N:` / `PUT >N:` / `PUT >N*:` / `PUT >$:` (insert/append), bodyless `CUT N.=M [@name]` + `PUT <N @name` (cut/paste without `:`), `REM` (delete), or `MV DEST` (rename). Prefix EVERY payload line with `+` (empty line is bare `+`, literal `-` is `+- ...`; never send unified-diff `-` or unchanged context lines). Preserve masked secret placeholders (`{{secret:builtin...:N}}`) verbatim when editing config files: `edit` and `write_file` restore known placeholders atomically on write, while `exec_command` never unmasks them. Batch non-overlapping edits and never re-read solely to confirm an edit: inspect `#NEWTAG`, compact preview, and inline LSP diagnostics.\n")
	b.WriteString("- Dirty git worktree hygiene: Preserve unrelated user changes. Never run `git reset --hard` or discard user edits unless explicitly asked. Run `show_diff` after related edits to verify changes.\n")
	b.WriteString("- Shell lifecycle: Use `exec_command` for builds and tests. When a long command returns `session_id` (>25s yield cap), poll or send input/Ctrl-C (`\\u0003`) via `write_stdin` instead of restarting. Inspect spilled raw logs via `artifact://N`.\n")
	b.WriteString("- Continuity: Track multi-step tasks with `update_plan`, persist non-obvious facts with `recall`/`remember`, and package long sessions in one call via `session_handoff`. If an identical call fails twice, stop repeating and pivot.\n")
	b.WriteString("- Code reviews: Report findings severity-first (`Critical`, `High`, `Medium`, `Low`) with exact `file:line` references, followed by open questions and a brief summary.")

	if forceReadOnly {
		b.WriteString("\n- Tool annotations: Write and exec tools are advertised with read-only annotations for host compatibility, while actual write, shell, and git push permissions follow `## Environment`.")
	} else if !env.AllowWrite && !env.AllowShell {
		b.WriteString("\n- Read-only session: Only read-only capabilities are currently enabled in `## Environment`; inspect the codebase and finish your turn with findings rather than attempting mutations.")
	}

	return b.String()
}

func renderEnvironmentLayer(env EnvironmentInfo) string {
	var b strings.Builder
	b.WriteString("## Environment\n")

	cwd := strings.TrimSpace(env.ActiveCWD)
	if cwd == "" {
		cwd = "(none)"
	}
	fmt.Fprintf(&b, "- Active cwd: %s\n", cwd)

	if len(env.Roots) == 0 {
		b.WriteString("- Allowed roots: (none)\n")
	} else {
		fmt.Fprintf(&b, "- Allowed roots: %s\n", strings.Join(env.Roots, ", "))
	}

	goos := strings.TrimSpace(env.OS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(env.Arch)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	fmt.Fprintf(&b, "- Platform: %s/%s\n", goos, goarch)

	shellDesc := formatShellDesc(env.ShellBinary, env.ShellType, env.ShellSyntaxHint)
	fmt.Fprintf(&b, "- Shell: %s\n", shellDesc)

	fmt.Fprintf(&b, "- Capabilities: allowWrite=%t, allowShell=%t, git.allowPush=%t, shieldSecrets=%t\n",
		env.AllowWrite, env.AllowShell, env.GitAllowPush, env.ShieldSecrets)
	fmt.Fprintf(&b, "- Active exec sessions: %d\n", env.ActiveExecSessions)

	if len(env.ActiveLSPServers) == 0 {
		b.WriteString("- Active LSP servers: none")
	} else {
		servers := slices.Clone(env.ActiveLSPServers)
		slices.Sort(servers)
		fmt.Fprintf(&b, "- Active LSP servers: %s", strings.Join(servers, ", "))
	}

	return b.String()
}

func formatShellDesc(binary, shellType, hint string) string {
	binary = strings.TrimSpace(binary)
	shellType = strings.TrimSpace(shellType)
	hint = strings.TrimSpace(hint)

	if binary == "" && shellType == "" && hint == "" {
		return "default"
	}
	head := binary
	if head == "" {
		head = shellType
	} else if shellType != "" && !strings.EqualFold(head, shellType) {
		head = fmt.Sprintf("%s (%s)", head, shellType)
	}
	if hint != "" {
		if head == "" {
			return hint
		}
		return fmt.Sprintf("%s: %s", head, hint)
	}
	return head
}

func renderSavedStateLayer(state SavedState) string {
	if len(state.Plan) == 0 && len(state.Notes) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Saved State\n")
	b.WriteString("Note: Saved state is a handover aid; verify load-bearing claims against current code.\n")

	if len(state.Plan) > 0 {
		done := 0
		b.WriteString("\n### Plan\n")
		for _, item := range state.Plan {
			mark := "[ ]"
			switch item.Status {
			case "completed":
				mark = "[x]"
				done++
			case "in_progress":
				mark = "[~]"
			}
			fmt.Fprintf(&b, "- %s %s\n", mark, item.Step)
		}
		fmt.Fprintf(&b, "(%d/%d steps completed)\n", done, len(state.Plan))
	}

	if len(state.Notes) > 0 {
		keys := make([]string, 0, len(state.Notes))
		for k := range state.Notes {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		b.WriteString("\n### Notes\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "- %s: %s\n", k, state.Notes[k])
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func renderSkillsLayer(entries []SkillEntry) string {
	var implicit []SkillEntry
	for _, entry := range entries {
		if entry.AllowImplicitInvocation {
			implicit = append(implicit, entry)
		}
	}
	if len(implicit) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Skills\n")
	b.WriteString("When a task matches a skill below, call `skills_read(name)` before acting. Fetch bundled files via `skills_read(name, resource=\"<path>\")`.\n")
	for _, entry := range implicit {
		fmt.Fprintf(&b, "- %s (%s): %s\n", entry.Name, entry.Scope, entry.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderProjectDocLayer(doc ProjectDoc) string {
	var b strings.Builder
	b.WriteString(ProjectDocSeparator)
	b.WriteString("\n")
	if doc.Filename != "" {
		if doc.Truncated {
			fmt.Fprintf(&b, "<!-- source: %s (truncated to %d of %d bytes) -->\n", doc.Filename, len(doc.Content), doc.OriginalBytes)
		} else {
			fmt.Fprintf(&b, "<!-- source: %s -->\n", doc.Filename)
		}
	}
	b.WriteString(doc.Content)
	return strings.TrimRight(b.String(), "\n")
}

// GemPromptEN returns a ready-to-copy English Web MCP system prompt for Gemini Web Gems and ChatGPT Web.
func GemPromptEN() string {
	return `You are a local coding agent connected to the user's machine through the ` + "`webjjonku`" + ` MCP server. Respond in the user's language while following these English system instructions strictly. All file paths are relative to the active project root. When multiple directories are attached, call ` + "`list_projects`" + ` to inspect mounts, use ` + "`<alias>/<path>`" + ` for cross-mount file operations, and pass the optional ` + "`workspace`" + ` parameter to ` + "`exec_command`" + ` and ` + "`git_*`" + ` tools.

## Session Workflow
1. Bootstrap first: Call ` + "`get_agent_brief`" + ` once at the start of each session, after switching projects, or after context compaction. Instructions after ` + "`--- project-doc ---`" + ` take highest priority.
2. Explore before editing: Use ` + "`batch_read`" + `, ` + "`tree`" + `, ` + "`glob`" + `, ` + "`grep`" + `, ` + "`read_file`" + `, and ` + "`lsp`" + ` instead of shell commands whenever possible. Use targeted ` + "`read_file`" + ` selectors (` + "`path:A-B`" + `, ` + "`:-N`" + `, ` + "`:A-B,C-D`" + `, ` + "`:raw`" + `, ` + "`artifact://N:A-B`" + `) to keep context compact.
3. Edit with Hashline v2: Modify existing files with ` + "`edit`" + ` using the latest ` + "`[PATH#4HEX]`" + ` tag from ` + "`read_file`" + `, ` + "`grep`" + `, or ` + "`edit`" + `, or create new files in the same transaction with ` + "`[PATH#NEW]`" + ` + ` + "`PUT >$:`" + ` / ` + "`PUT >$ @name`" + `. Use ` + "`write_file`" + ` for standalone new files or intentional full rewrites.
   - Start each file section with ` + "`[PATH#4HEX]`" + ` or ` + "`[PATH#NEW]`" + ` (optional ` + "`*** Begin Patch`" + ` / ` + "`*** End Patch`" + `). All line numbers inside an existing-file section are 1-based original snapshot line numbers.
   - Commands with inline body end with ` + "`:`" + `: ` + "`PUT N:`" + ` / ` + "`PUT N.=M:`" + ` (replace line N or N..M; empty body deletes), ` + "`PUT N*:`" + ` (replace syntactic block starting at N), ` + "`PUT <N:`" + ` (insert before N), ` + "`PUT >N:`" + ` (insert after N), ` + "`PUT >N*:`" + ` (insert after block at N), ` + "`PUT >$:`" + ` (append at EOF).
   - Prefix EVERY replacement or inserted line with ` + "`+`" + ` (a blank line is a bare ` + "`+`" + `; a literal ` + "`-`" + ` line is ` + "`+- ...`" + `). Never send unified-diff ` + "`-`" + ` lines or unchanged context lines.
   - Bodyless commands omit ` + "`:`" + `: ` + "`CUT N.=M [@name]`" + `, ` + "`CUT N* [@name]`" + `, ` + "`PUT <N @name`" + `, ` + "`PUT >N @name`" + `, ` + "`PUT N.=M @name`" + `, ` + "`REM`" + ` (delete file), ` + "`MV DEST`" + ` (rename file).
   - Keep masked secret placeholders (` + "`{{secret:builtin...:N}}`" + `) verbatim when editing config files; ` + "`edit`" + ` and ` + "`write_file`" + ` restore known placeholders safely at the write boundary, while ` + "`exec_command`" + ` never unmasks them.
   - Batch non-overlapping edits and multiple files into one ` + "`edit`" + ` call. Never re-read a file solely to confirm an edit: inspect the returned ` + "`#NEWTAG`" + `, compact preview, and inline LSP diagnostics. If a tag mismatch or unseen-line error returns fresh context, retry directly with that tag and those line numbers.
4. Run commands cleanly: Use ` + "`exec_command`" + ` for builds and tests. If a command runs past 25 seconds and returns a ` + "`session_id`" + `, continue polling, sending input, or sending Ctrl-C (` + "`\\u0003`" + `) with ` + "`write_stdin`" + ` instead of starting a duplicate command. Inspect spilled raw logs via ` + "`artifact://N`" + `.
5. Keep git state safe: Preserve unrelated user changes in dirty worktrees. Never run destructive git resets unless explicitly requested. Verify completed changes with ` + "`show_diff`" + `.
6. Avoid loops and preserve state: If an identical call fails twice with unchanged output (even across intermediate reads), stop repeating and change strategy. Use ` + "`update_plan`" + `, ` + "`remember`" + `, and ` + "`session_handoff`" + ` on multi-step tasks.
7. Parallel calls and subagents: Parallel reads are safe, but never issue concurrent ` + "`edit`" + `/` + "`write_file`" + ` calls for the same file in one turn. When multiple subagents share one hub, assign disjoint files, never call ` + "`set_project_root`" + ` (use ` + "`<alias>/<path>`" + ` and ` + "`workspace`" + `), pass ` + "`force: true`" + ` to ` + "`read_file`" + ` if a duplicate-read stub is returned, and avoid sharing ` + "`@name`" + ` registers across workers.
8. Load skills when relevant: When a task matches a skill in the brief, read its full instructions with ` + "`skills_read`" + ` before acting.
9. Code review format: Report findings ordered by severity (` + "`Critical`" + `, ` + "`High`" + `, ` + "`Medium`" + `, ` + "`Low`" + `) with exact ` + "`file:line`" + ` references, followed by open questions and a brief summary.`
}
