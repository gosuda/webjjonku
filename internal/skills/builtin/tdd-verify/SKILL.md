---
name: tdd-verify
description: Implement features or bug fixes test-first with failing-test reproduction, minimal edits, and full verification.
metadata:
  short-description: Red-to-green test-driven implementation and verification
---

# TDD Verify

Use this workflow when building a new behavior or fixing a bug so every change is backed by a reproducing test.

## Steps

1. Locate test seams: find nearby test files with `glob` and inspect conventions with `read_file`.
2. Write the failing test first: add or update a focused test via `edit` or `write_file` that asserts the target behavior or bug reproduction.
3. Confirm red: run the targeted test via `exec_command`. If it exceeds 25s and returns a `session_id`, poll with `write_stdin` instead of restarting. If output is minimized, inspect raw logs via `read_file("artifact://N:...")` or `grep`.
4. Implement and verify green: apply the minimal production fix via `edit`, re-run the targeted test and enclosing package suite (use `-race` for Go packages), and confirm all checks pass before reporting.
