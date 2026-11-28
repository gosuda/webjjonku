---
name: code-review
description: Audit working-tree changes or diffs for correctness, concurrency, security boundaries, and test gaps with severity-first reporting.
metadata:
  short-description: Severity-first diff review and cross-file impact audit
---

# Code Review

Use this workflow when reviewing working-tree diffs, pull requests, or auditing code quality and security boundaries.

## Steps

1. Inspect full diff safely: run `show_diff(since="git_head", advance=false)` (or `since="project_open"` for session-only changes) so the incremental diff cursor is not mutated.
2. Check cross-file impact: verify callers, interface implementations, and diagnostics using `lsp(action="references"|"diagnostics")` and `grep`.
3. Audit high-risk surfaces: check correctness, boundary conditions, race conditions, error handling, path/input confinement, secret exposure, and missing test coverage.
4. Report severity-first: list findings ordered by severity (`Critical`, `High`, `Medium`, `Low`) with exact `file:line` references, followed by open questions or assumptions, and a concise summary last. If no defects are found, explicitly note residual risks or untested paths.
