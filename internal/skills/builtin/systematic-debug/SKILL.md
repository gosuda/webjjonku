---
name: systematic-debug
description: Diagnose bugs, flaky tests, panics, or unexpected behavior with evidence-first root-cause tracing and strict pivot discipline.
metadata:
  short-description: Evidence-driven root-cause debugging and pivot discipline
---

# Systematic Debug

Use this workflow when investigating failures, panics, race conditions, or unexpected runtime output.

## Steps

1. Capture exact evidence: run the failing command via `exec_command` and read the full error or stacktrace (using `read_file("artifact://N:...")` when output spills).
2. Trace root cause: follow callers and definitions with `lsp(action="definition"|"references")` and ranged `read_file` rather than guessing from filenames.
3. Test one hypothesis at a time: state one falsifiable cause, verify it with a minimal probe or targeted test, and inspect the result.
4. Pivot rule: if an identical command or edit fails twice with unchanged output, stop repeating immediately, challenge your assumptions, and switch strategy.
5. Lock the fix: add a regression test covering the root cause, verify green, and review final changes with `show_diff`.
