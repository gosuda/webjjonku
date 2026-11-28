---
name: hashline-edit-verify
description: Edit existing files safely with Hashline v2 tags, batched mutations, block anchors, cut-and-paste registers, inline LSP diagnostics, and incremental diff verification.
metadata:
  short-description: Safe batched Hashline v2 editing and verification
---

# Hashline Edit Verify

Use this workflow whenever modifying existing files with the `edit` tool to avoid stale-line edits, syntax errors, and wasted round-trips.

## 1. Obtain the latest `[PATH#4HEX]` snapshot tag

- Call `read_file` (or `batch_read` / `grep`) on the lines you intend to edit.
- Every read header looks like `[path/to/file.go#4A12]` where `4A12` is the 4-hex-digit `xxh32` tag of the file snapshot.
- In multi-mount hubs, prefix files outside the active workspace with their alias, for example `[frontend/src/App.tsx#9C04]`.
- `grep` also seeds `EditStore` for matched lines, and every successful `edit` or `write_file` returns `[PATH#NEWTAG]` for immediate follow-up edits.

## 2. Write a valid Hashline v2 patch

Start each file section with `[PATH#4HEX]` for existing files or `[PATH#NEW]` to create a new file in the same transaction (envelopes `*** Begin Patch` and `*** End Patch` are optional; `*** Abort` cancels the whole patch without writing). All line numbers inside an existing-file section are 1-based original coordinates from that `[PATH#4HEX]` snapshot, even when you combine multiple hunks in one section. `[PATH#NEW]` fails if the file already exists (unless removed by an earlier `REM` in the same patch) and accepts `PUT >$:`, `PUT >$ @name`, or `PUT <1:`.

### Inline-body commands (end with `:`)

Prefix EVERY replacement or inserted line with `+`.

- A blank line is a single `+` with nothing after it.
- A literal line starting with `-` (such as a Markdown bullet or YAML list item) MUST be written as `+- item`.
- NEVER include unified-diff `-` deletion lines or unchanged context lines.

| Command | Meaning |
| --- | --- |
| `PUT N:` | Replace single line `N` (empty body deletes line `N`) |
| `PUT N.=M:` | Replace inclusive lines `N` through `M` (empty body deletes `N..M`) |
| `PUT N*:` | Replace syntactic block starting at line `N` (Go AST node including its leading doc comment, `{}` block, indented Python/YAML block, or Markdown heading section) |
| `PUT <N:` | Insert lines immediately before line `N` |
| `PUT >N:` | Insert lines immediately after line `N` |
| `PUT >N*:` | Insert lines immediately after the syntactic block starting at line `N` |
| `PUT >$:` | Append lines at end of file |

### Bodyless commands (NO trailing `:`)

| Command | Meaning |
| --- | --- |
| `CUT N.=M [@name]` | Delete lines `N..M` and store them in the anonymous buffer or named `@name` register |
| `CUT N* [@name]` | Delete syntactic block starting at line `N` and store it in a buffer or `@name` register |
| `PUT <N [@name]` | Paste before line `N` (omit `@name` only when exactly one anonymous `CUT` is pending) |
| `PUT >N [@name]` | Paste after line `N` |
| `PUT >N* [@name]` | Paste after block starting at line `N` |
| `PUT >$ [@name]` | Paste at end of file |
| `PUT N.=M @name` | Replace lines `N..M` with `@name` (`@name` is required for range/block paste) |
| `PUT N* @name` | Replace block starting at line `N` with `@name` |
| `REM` | Delete file (may only combine with bodyless `CUT` in the same section) |
| `MV DEST` | Rename or move file within the same root (wrap paths containing spaces in quotes) |

### Example: block replace, pure insert, and cross-file cut-and-paste in one `edit` call

```text
*** Begin Patch
[internal/app/server.go#4A12]
PUT >6:
+	"strings"
PUT 18*:
+func NewServer(addr string) *Server {
+	return &Server{addr: strings.TrimSpace(addr)}
+}
PUT >42*:
+
+// HealthCheck reports server liveness.
+func (s *Server) HealthCheck() bool { return s != nil }
CUT 70* @helper

[internal/app/helpers.go#8B3F]
PUT >$:
+
PUT >$ @helper
*** End Patch
```

## 3. Rules that prevent parse and validation failures

- Choose the safest directive for each change:
  - Pure insertion (adding imports, struct fields, new `if` branches, or new functions without altering neighbors): use `PUT <N:`, `PUT >N:`, `PUT >N*:`, or `PUT >$:` instead of `PUT N.=M:` so adjacent lines are never overwritten.
  - Full syntactic block replacement (`func`, `type`, `import (...)`, `if`/`for`/`switch`, `struct`, `interface`, Go doc-comment + declaration, indented Python/YAML blocks, Markdown sections): use `PUT N*:`.
  - Narrow interior slice replacement: use `PUT N.=M:` (inclusive of `M`) and double-check line `M`.
- Do not partially overlap two range edits (`PUT` / `CUT`) in the same section.
- Use named `@name` registers whenever you perform more than one `CUT` before pasting, or when moving code across separate `edit` calls (named registers persist after a successful call; the anonymous buffer is cleared per call).
- Use `write_file` for standalone new files or intentional full-file rewrites, or `[PATH#NEW]` inside `edit` when creating a file alongside existing-file edits (or pasting a `CUT @name` register into a new file).
- Preserve indentation exactly after the leading `+` (tabs vs spaces). `edit` preserves each existing line's original LF or CRLF line ending and rejects files or patches containing NUL bytes.
- Preserve secret placeholders (`{{secret:builtin...:N}}`) verbatim when editing config or `.env` files. `edit` and `write_file` restore known placeholders strictly at the write boundary and fail closed on unknown placeholders; `exec_command` never unmasks them.

## 4. Handle errors and verify without re-reading

- **Boundary warnings and inline LSP diagnostics**: If an edit introduces a syntax or delimiter regression on a previously clean code file, `edit` still writes the file (allowing intentional multi-step refactors) and immediately emits `[BOUNDARY WARNING: ...]` with concrete parser details, a `PUT K*:` enclosing-block suggestion when applicable, and `<lsp_diagnostics>`. Fix it on the next edit against the returned `#NEWTAG` without re-reading.
- **Unseen lines error**: If you reference lines that were not yet observed in `read_file` or `grep` (including lines shifted down by an earlier edit), `edit` reveals up to 40 unseen lines inline (when lines are at most 512 columns wide), prints any uniform shift offset, and marks them seen so you can retry immediately without an extra `read_file` call.
- **Tag mismatch / stale tag**: When a file changed since `#4HEX`, Hashline v2 automatically attempts Myers diff recovery guarded by 5 mislanding checks (adjacent context, uniform offset, enclosing syntax context, unshifted mislanding, syntax regression). If recovery fails closed, the error returns the current `[PATH#ACTUAL]` and `+/-2` lines around your anchors.
- **Verification**: NEVER call `read_file` solely to verify a successful edit. Inspect the returned `[PATH#NEWTAG]`, the `- replaced N..M (...)` boundary summary, any `- dropped N: "..."` lines (which expose statements silently deleted even when syntax stays valid), any `[BOUNDARY WARNING]`, and `<lsp_diagnostics>` directly, fix any issues immediately, and run `show_diff` once after completing the related change set.
