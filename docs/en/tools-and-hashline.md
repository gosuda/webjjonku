# Tools and Hashline v2 technical reference

This reference documents the MCP wire contract, all 32 native tools (Categories A through H), multi-mount alias routing, Hashline v2 editing, artifact spilling, inline LSP diagnostics, built-in skills, and SnapCompact visual frame packing.

---

## Wire contract and multi-mount routing

- **Tool naming**: Lowercase `snake_case`, fixed 32-tool catalog.
- **Annotations**: Every tool declares `destructiveHint: false` and `openWorldHint: false`. `readOnlyHint` reflects the tool's read-only status unless `forceReadOnlyAnnotations` is enabled.
- **Multi-mount addressing**: When multiple directories are attached to a profile Hub via `webjjonku up`:
  - Any file path tool accepts `<alias>/<relative-path>` (for example `frontend/src/App.tsx`) to target another mount without switching the active root.
  - `exec_command`, `git_status`, `git_log`, `show_diff`, `git_commit`, and `git_push` accept an optional `workspace` parameter (mount alias or canonical root path) and automatically execute using that mount's captured shell environment.

---

## Complete tool catalog (32 native tools)

### Category A: Workspace and environment (5 tools)

1. `get_agent_brief`: Returns the 5-layer agent brief (Discipline, Environment, Saved State, Skills, and project doc).
2. `list_projects`: Lists all attached workspace mounts (aliases, paths, active marker, and effective Git email).
3. `set_project_root`: Switches the active workspace root within allowed roots, with optional detached git worktree creation (`create_worktree=true`).
4. `get_environment`: Returns OS/arch, active `cwd`, allowed roots, shell metadata, capability flags, active exec sessions, and active LSP servers.
5. `get_project_doc`: Re-reads the highest-precedence project instruction file (`AGENTS.override.md` -> `AGENTS.md` -> `GEMINI.md` -> `CLAUDE.md`, `32 KiB` cap).

### Category B: File operations and search (8 tools)

6. `read_file`: Reads workspace files or `artifact://N` logs with inline selectors (`:N`, `:A-B`, `:A+N`, `:-N`, `:A-B,C-D`, `:raw`), folding on 100+ line files, `[PATH#4HEX]` tags, and duplicate-read caching (`force=true` to re-emit).
7. `batch_read`: Runs up to 16 parallel `read`, `grep`, and `glob` sub-requests with deduplication.
8. `write_file`: Atomically writes files via `*os.Root` with optional `expected_tag` guard and inline post-edit LSP diagnostics.
9. `edit`: Applies Hashline v2 patches (`PUT`, `CUT`, `@name` registers, `REM`, `MV`) with Myers stale-tag recovery and inline post-edit LSP diagnostics.
10. `list_directory`: Lists directory entries with type and size metadata.
11. `tree`: Bounded recursive ASCII directory tree.
12. `glob`: `doublestar/v4` file matching sorted by mtime descending.
13. `grep`: Searches file contents via `rg --json` (with Pure Go RE2 fallback), sensitive-path filtering, prefix-folded output, and `EditStore` tag seeding.

### Category C: Language Server Protocol (1 tool)

14. `lsp`: Code intelligence (`diagnostics`, `definition`, `type_definition`, `implementation`, `references`, `hover`, `symbols`, `rename`, `code_actions`) using per-mount shell environments and `*os.Root` atomic writes with write-policy validation.

### Category D: Execution and shell (2 tools)

15. `exec_command`: Executes commands in the target workspace using its captured shell environment (with `PWD` synced and `WEBJJONKU_*` scrubbed), auto-promoting long runs to a resident `session_id`.
16. `write_stdin`: Polls output, sends stdin, or sends `\u0003` interrupt to an active exec session.

### Category E: Git operations (5 tools)

17. `git_status`: Safe `git status --porcelain=v1 -b` with hooks disabled (`core.hooksPath=<null>`).
18. `git_log`: Formatted commit history.
19. `show_diff`: Unified diffs against pre-mutation checkpoints or `HEAD` using a temporary `GIT_INDEX_FILE` without mutating the repo index.
20. `git_commit`: Validates `git.allowedGitEmails` against effective Git identity before staging and committing.
21. `git_push`: Safe non-force push (`refs/heads/<branch>:refs/heads/<branch>`) gated by `git.allowPush`.

### Category F: Memory, plan, and handoff (6 tools)

22. `recall`, 23. `remember`, 24. `update_memory_note`, 25. `forget_memory_note`: Profile-isolated persistent memory notes within a `16 KiB` budget.
26. `update_plan`: Replaces the active execution checklist (at most one `in_progress` step).
27. `session_handoff`: Writes a 6-section handoff snapshot to `.webjjonku/handoffs/<ts>.md` with optional SnapCompact PNG frames.

### Category G: Skills (2 tools)

28. `skills_list`, 29. `skills_read`: Discover and read repository, user, and 6 embedded starter skills (`codebase-explore`, `hashline-edit-verify`, `tdd-verify`, `systematic-debug`, `code-review`, `session-handoff`).

### Category H: Media, SnapCompact, and time (3 tools)

30. `view_image`: Inspects and resizes image files in Pure Go.
31. `pack_to_frames`: Renders large files, artifacts, diffs, or handoffs into compact indexed PNG frames (`8on22-bw`) via Pure Go SnapCompact (`mcp_image` default mode emits MCP `ImageContent` and saves PNG files; `file_only` saves files only).
32. `clock_curr_time`: Current server UTC and local time.

---

## Hashline v2 patch syntax

```text
*** Begin Patch
[main.go#4A12]
PUT 10.=12:
+func Hello() {
+	fmt.Println("hello, webjjonku")
+}
*** End Patch
```

Supported commands: `PUT N.=M:` (replace lines `N..M`), `PUT <N:` (insert before `N`), `PUT >N:` (insert after `N`), `PUT >$:` (append at EOF), `CUT N.=M [@name]`, `PUT <N @name` (paste register), `REM` (delete file), `MV DEST` (rename file).
