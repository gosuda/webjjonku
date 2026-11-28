---
name: hashline-edit-verify
description: Edit existing files safely with Hashline v2 tags, batched mutations, inline LSP diagnostics, and incremental diff verification.
metadata:
  short-description: Safe batched Hashline v2 editing and verification
---

# Hashline Edit Verify

Use this workflow whenever modifying existing files to minimize round-trips and avoid stale-line edits.

## Steps

1. Obtain snapshot tags: fetch `[PATH#4HEX]` headers via `read_file` or `grep` (note that `grep` seeds `EditStore` for matched lines).
2. Batch edits cleanly: group non-overlapping edits across one or more files into a single `edit` call using `PUT N.=M:`, `PUT <N:`, `PUT >N:`, `PUT >$:`, and `CUT`/`@name` registers. Use `write_file` only for new files or intentional full rewrites.
3. Trust returned verification: NEVER call `read_file` solely to confirm an edit. Inspect the returned `[PATH#NEWTAG]`, compact preview, and inline LSP diagnostics directly.
4. Close the loop: fix any newly introduced LSP diagnostics immediately, then call `show_diff` once after completing the related change set.
