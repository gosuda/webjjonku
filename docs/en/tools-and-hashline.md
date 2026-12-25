# Tools and Hashline v2 technical reference

Look up the 32 MCP tools, then use the Hashline v2 reference for patch syntax, file tags, and recovery.

---

## Wire contract and multi-mount routing

- **Tool naming**: Lowercase `snake_case`, fixed 32-tool catalog.
- **Annotations**: Every tool declares `destructiveHint: false` and `openWorldHint: false`. `readOnlyHint` defaults to `true` for all tools because `forceReadOnlyAnnotations` is enabled by default; disable it to reflect each tool's actual read-only status.
- **Multi-mount addressing**: When multiple directories are attached to a profile Hub via `webjjonku up`:
  - Use `<alias>/<relative-path>` (for example `frontend/src/App.tsx`) to reach another mount without switching roots. If the active directory contains an entry named after the other mount's alias, that entry wins. Use the absolute path to reach the other mount.
  - `exec_command`, `git_status`, `git_log`, `show_diff`, `git_commit`, and `git_push` accept an optional `workspace` parameter (mount alias or canonical root path) and automatically execute using that mount's captured shell environment.

---

## Complete tool catalog (32 native tools)

### Category A: Workspace and environment (5 tools)

1. `get_agent_brief`: Returns the 5-layer agent brief (Discipline, Environment, Saved State, Skills, and project doc).
2. `list_projects`: Lists projects under the allowed roots. Mounted roots include their aliases and Git email when available.
3. `set_project_root`: Switches the active workspace root within allowed roots, with optional detached git worktree creation (`create_worktree=true`). With an explicit `chat_id`, only that chat switches. A failed save leaves the previous selection in place.
4. `get_environment`: Returns OS/arch, active `cwd`, allowed roots, shell metadata, capability flags, active exec sessions, and active LSP servers.
5. `get_project_doc`: Re-reads the highest-precedence project instruction file (`AGENTS.override.md` -> `AGENTS.md` -> `GEMINI.md` -> `CLAUDE.md`, `32 KiB` cap).

### Category B: File operations and search (8 tools)

6. `read_file`: Reads workspace files or `artifact://N` logs with inline selectors (`:N`, `:A-B`, `:A+N`, `:-N`, `:A-B,C-D`, `:raw`), folding on 100+ line files, `[PATH#4HEX]` tags, and duplicate-read caching (`force=true` to re-emit).
7. `batch_read`: Runs up to 16 `read`, `grep`, and `glob` requests in parallel. It runs duplicates once and shares the output budget among distinct requests. A truncated read does not mark the whole file as read.
8. `write_file`: Atomically writes files via `*os.Root` with optional `expected_tag` guard, NUL byte rejection, edit-boundary reversible secret restoration, and protected inline post-edit LSP diagnostics.
9. `edit`: Applies Hashline v2 patches (`PUT`, `CUT`, `@name` registers, `REM`, `MV`, `[PATH#NEW]`) with replaced-boundary summaries, delimiter/syntax balance warnings, Myers stale-tag recovery, and protected inline post-edit LSP diagnostics.
10. `list_directory`: Lists directory entries with type and size metadata.
11. `tree`: Bounded recursive ASCII directory tree.
12. `glob`: `doublestar/v4` file matching sorted by mtime descending.
13. `grep`: Searches with `rg --json` or Go's RE2 fallback, filters sensitive paths, and groups results by path. In `files_only` mode, each displayed file counts once.

### Category C: Language Server Protocol (1 tool)

14. `lsp`: Code intelligence (`diagnostics`, `definition`, `type_definition`, `implementation`, `references`, `hover`, `symbols`, `rename`, `code_actions`) using per-mount shell environments and `*os.Root` atomic writes with write-policy validation.

### Category D: Execution and shell (2 tools)

15. `exec_command`: Runs commands in the target workspace's shell environment. It sets `PWD`, removes internal `WEBJJONKU_*` variables, and returns a `session_id` for long runs.
16. `write_stdin`: Polls output, sends stdin, or sends `\u0003` interrupt to an active exec session. On pipes without deadline support, cancelling a blocked write closes the input stream. You can still poll output or interrupt the process. Cancelling a queued write leaves the active one alone.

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

## Hashline v2 editing reference (agent guide)

`edit` uses snapshot tags and line numbers. You can change several ranges or files in one call without copying the surrounding text.

### 1. Snapshot tags (`[PATH#4HEX]`)

- A tagged `read_file` response begins with a header like `[internal/app/server.go#4A12]` where `4A12` is the 4-character uppercase hex tag computed from the lower 16 bits of `xxh32` over the file content (BOM-stripped, CRLF-normalized, trailing spaces/tabs per line ignored).
- For files with retained snapshots, `grep` records complete lines shown to the current chat in `EditStore`. Clipped lines, omitted rows, and filenames alone do not count as viewed lines. When `edit` or `write_file` returns `[PATH#NEWTAG]`, use that tag for the next edit.
- Files up to `4 MiB` retain full snapshots for seen-line tracking and stale-tag recovery; files from `4 MiB` to `64 MiB` are tagged without retained snapshots; files over `64 MiB` are untagged.
- On write, `edit` preserves the original file's UTF-8 BOM, per-line mixed LF/CRLF line endings, and trailing newline style, and rejects binary files or patches containing NUL bytes.
- To create a new file inside the same transactional `edit` call (including pasting a `CUT @name` register into the new file), start a section with `[PATH#NEW]` and use `PUT >$:`, `PUT >$ @name`, or `PUT <1:`. `[PATH#NEW]` fails closed if the file already exists (unless removed by an earlier `REM` in the same patch).
- When `shieldSecrets` is enabled, MCP tool outputs mask single-line secrets using stable reversible placeholders (`{{secret:builtin<i>:<n>}}`). `edit` and `write_file` restore known placeholders strictly at the write boundary (failing closed on unknown placeholders matching masker grammar), while `exec_command` never unmasks placeholders.
- In multi-mount hubs, reference files outside the active root using their mount alias prefix, such as `[frontend/src/App.tsx#9C04]`.

### 2. Patch envelope and coordinate rules

- Envelopes `*** Begin Patch` and `*** End Patch` are optional (blank lines outside `+` payload rows act as separators). Including `*** Abort` cancels the entire patch without writing anything.
- Start each target file with `[PATH#4HEX]`, followed by one or more directives (`PUT`, `CUT`, `REM`, `MV`).
- **Original snapshot coordinates**: Every line number inside a `[PATH#4HEX]` section refers to the 1-based line numbers of that snapshot, even when you put multiple hunks in the same section.
- **No partial overlap**: Two concrete range operations (`PUT` / `CUT`) in the same section must not partially overlap. (Exact duplicate range hunks coalesce to the last hunk with a warning.)
- **Transactional staging**: `edit` validates every section before writing. If validation fails, no file changes. Each file replacement through `*os.Root` is atomic, but the patch as a whole is not. If a later write fails, `edit` tries to restore earlier files and their permissions. If a file changed again, rollback reports a conflict. Inspect affected paths before retrying.

### 3. Payload line rules (`+` prefix)

All inline-body commands end with a colon (`:`) and read payload lines immediately below the command header:

1. **Prefix EVERY replacement or inserted line with `+`**. Everything after the single leading `+` is written verbatim (including tabs or leading spaces for indentation).
2. **Blank lines** inside a replacement or insertion MUST be written as a bare `+` line. (A completely empty line with no `+` is treated as a separator between directives, not as a blank payload line.)
3. **Literal `-` lines** (such as Markdown bullets `- item` or YAML list items) MUST be prefixed with `+`, written as `+- item`.
4. **Never send unified-diff `-` deletion lines or unchanged context lines**. The anchor (`N.=M`, `<N`, `>N`, `N*`) defines which lines are replaced or where lines are inserted.

### 4. Complete operation catalog

#### Inline-body commands (require trailing `:`, payload lines prefixed with `+`)

| Command | Behavior |
| --- | --- |
| `PUT N:` | Replace single line `N`. If no `+` lines follow, deletes line `N`. |
| `PUT N.=M:` | Replace inclusive lines `N` through `M` (lenient separators `N..M` and `N-M` are also accepted, as is a single ellipsis character between the numbers; prefer `N.=M`). Empty body deletes `N..M`. |
| `PUT N*:` | Replace the syntactic block starting at line `N`. Empty body deletes the block. |
| `PUT <N:` | Insert payload lines immediately before line `N` (requires at least one `+` line). |
| `PUT >N:` | Insert payload lines immediately after line `N` (requires at least one `+` line). |
| `PUT >N*:` | Insert payload lines immediately after the syntactic block starting at line `N`. |
| `PUT >$:` | Append payload lines at end of file. |

#### Bodyless commands (NO trailing `:`)

| Command | Behavior |
| --- | --- |
| `CUT N.=M [@name]` | Delete inclusive lines `N..M` (or single line `CUT N [@name]`) and store them in the anonymous buffer or named register `@name`. A trailing colon on CUT produces a warning and is ignored. |
| `CUT N* [@name]` | Delete the syntactic block starting at line `N` and store it in the anonymous buffer or `@name`. |
| `PUT <N [@name]` | Paste register before line `N`. Omit `@name` only when a single unconsumed anonymous `CUT` is pending in the same call. |
| `PUT >N [@name]` | Paste register after line `N`. |
| `PUT >N* [@name]` | Paste register after the syntactic block starting at line `N`. |
| `PUT >$ [@name]` | Paste register at end of file. |
| `PUT N.=M @name` | Replace lines `N..M` with `@name` (`@name` is mandatory for range pastes because omitting both `:` and `@name` is a parse error). |
| `PUT N* @name` | Replace the syntactic block starting at line `N` with `@name` (`@name` is mandatory). |
| `REM` | Delete the file. Takes no arguments and no `:`. May only be combined with bodyless `CUT` operations in the same section (for moving code out before deleting the file). |
| `MV DEST` | Rename or move the file within the same workspace root (automatically creates missing parent directories). Wrap `DEST` in single or double quotes if it contains spaces. |

### 5. Syntactic block anchors (`N*`)

When you use `N*` (`PUT N*:`, `PUT >N*:`, `CUT N*`, `PUT N* @reg`), Hashline v2 resolves the inclusive end line automatically by file type:

- **Go (`.go`)**: Parsed with `go/parser`; matches the widest AST construct starting at line `N` (`FuncDecl`, `GenDecl`, `TypeSpec`, `BlockStmt`, `IfStmt`, `ForStmt`, `RangeStmt`, `SwitchStmt`, `SelectStmt`, `CaseClause`, `CompositeLit`, `FuncLit`).
- **Indentation languages (`.py`, `.pyi`, `.yaml`, `.yml`, `.nim`)**: Line `N` must open an indented block (trailing `:` in Python/Nim, or `:` / leading `-` in YAML) and spans through the last deeper-indented body line.
- **Markdown (`.md`, `.mdx`)**: Line `N` must be a heading (`#`..`######`) and spans until the next heading of the same or higher level. Headings inside fenced code blocks do not start or end a section.
- **Brace languages (JS, TS, Rust, C, C++, Java, etc.)**: Matches balanced `{ ... }` starting on line `N` (or Allman `{` on line `N+1`), skipping comments, strings, and Rust lifetimes.
- If a block cannot be resolved unambiguously, `edit` fails closed and suggests using an explicit `PUT N.=M:` range.

### 6. Clipboard registers (`@name` vs anonymous)

- Register names match `@[A-Za-z0-9_-]{1,64}`.
- **Named registers (`@name`)** persist across successful `edit` calls in the Hub session and are rolled back automatically if a patch fails.
- **Anonymous buffer** (omitting `@name` on `CUT`) is scoped to a single `edit` call and rejects pasting if more than one anonymous `CUT` is unconsumed. Always use named `@name` registers when cutting multiple blocks or moving code across calls.

### 7. Examples

#### Multi-hunk edit inside one file

```text
*** Begin Patch
[internal/app/server.go#4A12]
PUT 10.=12:
+func Hello(name string) string {
+	return "hello, " + name
+}
PUT >25:
+
+func Ready() bool { return true }
*** End Patch
```

#### Cross-file block move and delete old file

```text
*** Begin Patch
[internal/legacy/old.go#1F90]
CUT 15* @migrated
REM

[internal/app/new.go#7C2B]
PUT >$:
+
PUT >$ @migrated
*** End Patch
```

#### Editing Markdown bullets (literal `-` prefix)

```text
[README.md#B304]
PUT >12:
+- First new item
+- Second new item
```

### 8. Provenance, unseen-line reveal, and stale-tag recovery

- **Seen-line provenance**: `EditStore` tracks lines shown by `read_file` or `grep`. If `edit` rejects an unseen range, it marks the revealed lines as seen only when it can show the entire range: at most `40` lines, each at most `512` Unicode code points wide. If the preview is truncated or too wide, use `read_file` before retrying.
- **Myers stale-tag recovery**: If a file changed on disk since `#4HEX` and the old snapshot is still retained, `edit` runs Myers diff recovery guarded by 5 mislanding checks:
  1. Adjacent context match around anchored lines
  2. Uniform line offset across all anchors in the section
  3. Enclosing syntax construct preservation
  4. Unshifted mislanding check (prevents accidental landing on identical duplicate code)
  5. Post-edit syntax regression check (`go/parser` for `.go`, balanced delimiters for other languages)
  - Bare `MV` or `REM` on a stale tag always rejects.
  - If any guard fails, `edit` returns `TagMismatchError` containing the current `[PATH#ACTUAL]` tag and `+/-2` lines around your referenced anchors so you can retry.
- **No-op loop protection**: Submitting the same no-op patch 3 times in a row triggers a hard stop to prevent infinite agent loops.
- **Verify without re-reading**: Check the diff preview, `[PATH#NEWTAG]`, and any inline LSP diagnostics in the `edit` response. Use `read_file` if the response omits context you need.
