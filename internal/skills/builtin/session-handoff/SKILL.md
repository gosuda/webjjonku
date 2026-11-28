---
name: session-handoff
description: Package long-session plan, durable notes, file operations, and next steps into a single-call resume handoff.
metadata:
  short-description: One-call session handoff for context rollover or chat transfer
---

# Session Handoff

Use this workflow when context grows large, before switching chats, or when pausing a multi-step task for later continuation.

## Steps

1. Sync task progress: call `update_plan` so `completed`, `in_progress`, and `pending` steps accurately reflect current state.
2. Save durable context: store non-obvious constraints, architectural decisions, or confirmed dead-ends via `remember` while staying within the 16 KiB memory budget.
3. Generate handoff in one call: invoke `session_handoff(goal=..., constraints=..., key_decisions=..., next_steps=..., save_snap_frames=...)` to capture auto-tracked file operations, diff stats, plan, notes, and artifact index.
4. Deliver resume package: return the saved handoff file path and the ready-to-paste resume prompt (plus the Studio Visual Pack path if `save_snap_frames=true` was requested).
