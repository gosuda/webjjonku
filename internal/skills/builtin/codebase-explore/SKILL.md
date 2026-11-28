---
name: codebase-explore
description: Explore an unfamiliar repository, trace call graphs, and locate symbols or configuration files with minimal turns.
metadata:
  short-description: Fast repository layout, symbol, and call-flow exploration
---

# Codebase Explore

Use this workflow when orienting in an unfamiliar codebase, locating symbols or configuration, or tracing call flows across packages.

## Steps

1. Map layout first: run `tree(depth=2)` or `glob` on key patterns to see directory boundaries, entrypoints, and test layout.
2. Combine targeted reads: use `batch_read` to run `grep` and ranged `read_file` calls (`path:1-80`, bare folded reads for long files) in parallel rather than sequential shell commands.
3. Follow semantic links: use `lsp(action="symbols")`, `lsp(action="definition")`, and `lsp(action="references")` to trace exact call graphs and type hierarchies instead of guessing with regex.
4. Keep durable findings: if exploration uncovers non-obvious architecture constraints or invariants needed across multiple turns, save concise notes with `remember`.
