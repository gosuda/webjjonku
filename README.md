# WebJjonku

Pure Go Web MCP server (`gosuda.org/webjjonku`) that connects multiple local developer directories to Google Gemini Web, ChatGPT Web, and HTTP MCP clients with zero browser automation, persistent URLs, profile isolation, and per-directory shell environments.

Built with Go `1.27.4` (`CGO_ENABLED=0`) and `github.com/modelcontextprotocol/go-sdk` (`v1.8.0`), `webjjonku` runs one lightweight local Hub per profile so you register your Web MCP connector once and attach or detach any number of local directories on the fly.

- **Persistent, zero-login Magic Link (default) + Bearer + lightweight OAuth 2.1**: Auto-generates a persistent 256-bit Magic Link (`/m/<key>/mcp`) that never changes across restarts (or pin your own static key with `--key` / `WEBJJONKU_KEY`). Also supports static Bearer tokens and scrypt-free OAuth 2.1 (PKCE S256 + Dynamic Client Registration for Gemini Web and ChatGPT Web) on `/mcp`.
- **Multi-Attach `webjjonku up` with per-directory shell environments**: Run `webjjonku up` in multiple terminal tabs and directories at once. Each terminal attaches to the same profile Hub over a local socket, capturing its live shell environment (`direnv`, `mise`, `GH_CONFIG_DIR`, `GIT_CONFIG_GLOBAL`, `AWS_PROFILE`, etc.) in memory per directory and detaching cleanly on `Ctrl-C`.
- **Work vs personal profile isolation**: Separate profiles (`--profile`, `WEBJJONKU_PROFILE`, or `.webjjonku-profile`) use isolated URL paths (`/<profile>/m/<key>/mcp`, `/<profile>/mcp`), keys, config, audit logs, memory, and `git.allowedGitEmails` commit guardrails so work and personal identities never mix.
- **Reverse-proxy sub-path native + built-in lightweight relay**: Mount cleanly under any reverse-proxy sub-path (`--base-path /jjonku`, Caddy, Nginx, Tailscale Serve), or self-host the embedded multi-profile WebSocket+Yamux relay via `webjjonku relay` and [Dockerfile.relay](Dockerfile.relay).
- **32 native agentic tools**: Hashline v2 editing (`xxh32` tags + Myers recovery), spill-before-minimize artifacts (`artifact://N`), inline post-edit LSP diagnostics, smart file selectors, loop guardrails, and Pure Go SnapCompact visual frame packing (`pack_to_frames`).

```bash
# Terminal 1: attach backend/ under the "work" profile (spawns profile Hub automatically)
cd ~/work/backend && webjjonku up --profile work --relay https://relay.example.com

# Terminal 2: attach frontend/ to the SAME Hub (no app re-registration needed!)
cd ~/work/frontend && webjjonku up --profile work
```

Contents: [Install](#install) | [Quick start](#quick-start) | [Documentation (EN / 한국어)](#documentation) | [Architecture](#architecture) | [Tools and optimizations](#tools-and-optimizations) | [Security](#security) | [CLI reference](#cli-reference) | [Development](#development)

## Install

Install directly with Go `1.27.4` in Pure Go mode (`CGO_ENABLED=0`):

```bash
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest
```

Or build from a local checkout:

```bash
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

## Quick start

### 1. Attach a workspace directory

Run `webjjonku up` inside any project directory:

```bash
webjjonku up
```

The first terminal automatically starts the profile Hub in the background, captures the current terminal's shell environment (after scrubbing internal `WEBJJONKU_*` variables), and prints:

- **Magic Link URL**: `https://<your-host>/m/wjm_.../mcp` (paste into Gemini Web or ChatGPT Web Custom MCP Connector with **No Auth**)
- **MCP URL**: `https://<your-host>/mcp` (use with **OAuth 2.1** + printed Approval Key, or `Authorization: Bearer wjb_...`)

Open a second terminal in another project directory and run `webjjonku up` again. Both directories appear as aliases (`backend`, `frontend`) under the exact same registered connector URL. Closing Terminal 1 detaches only `backend`; closing the last terminal automatically stops the Hub after a short idle grace period (unless `--keep-hub` is set).

### 2. Separate work and personal accounts

Create `.webjjonku-profile` in your work parent directory (`echo work > ~/work/.webjjonku-profile`) and lock allowed Git commit emails on that profile:

```bash
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

Work and personal Hubs run with separate ports, config directories, auth keys, memory notes, audit logs, and URL prefixes (`/work/...` vs `/personal/...`). Any `git_commit` whose effective Git email does not match `git.allowedGitEmails` is rejected immediately.

### 3. Expose over reverse proxy or built-in relay

- **Existing reverse proxy (Caddy / Nginx / Tailscale Serve)**: Forward a sub-path such as `/jjonku/work/*` directly to `http://127.0.0.1:3847` and configure:
  ```bash
  webjjonku --profile work config set-base-path /jjonku
  webjjonku --profile work config set-public-url https://my.domain/jjonku/work
  ```
- **Self-hosted lightweight relay (`webjjonku relay` + `Dockerfile.relay`)**:
  ```bash
  # On a public server (or via Dockerfile.relay)
  WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku relay --listen :8080 --base-path /jjonku

  # On your local machine
  WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku up --profile work --relay https://relay.example.com/jjonku
  ```

## Documentation

Full guides are available in English and Korean:

| Topic | English | 한국어 |
|-------|---------|--------|
| Installation, Multi-Attach, profiles, and Web MCP setup | [Getting Started](docs/en/getting-started.md) | [시작하기](docs/ko/getting-started.md) |
| Ready-to-copy Gemini Web and ChatGPT Web system prompts | [System Prompt Guide](docs/en/system-prompt.md) | [시스템 프롬프트 가이드](docs/ko/system-prompt.md) |
| Hub architecture, 3-way auth, relay, and security guardrails | [Architecture and Security](docs/en/architecture-and-security.md) | [아키텍처 및 보안](docs/ko/architecture-and-security.md) |
| 32 native tools, multi-mount routing, skills, and Hashline v2 | [Tools and Hashline v2 Reference](docs/en/tools-and-hashline.md) | [도구 및 Hashline v2 레퍼런스](docs/ko/tools-and-hashline.md) |
| CLI subcommands, `config.json`, relay server, and `Dockerfile.relay` | [CLI and Relay Reference](docs/en/cli-and-relay.md) | [CLI 및 릴레이 레퍼런스](docs/ko/cli-and-relay.md) |

## Architecture

```text
+------------------------------------------+
|  Gemini Web / ChatGPT Web / HTTP MCP     |
+------------------------------------------+
                     |
  HTTPS /<base>/<profile>/m/<key>/mcp  (Magic Link)
  HTTPS /<base>/<profile>/mcp          (Bearer / OAuth 2.1)
                     v
+------------------------------------------+
| Reverse Proxy (Caddy/Nginx/Tailscale)    |
|   OR built-in `webjjonku relay`          |
|   (Yamux over WebSocket, multi-profile)  |
+------------------------------------------+
                     |
           HTTP or net.Listener
                     v
+------------------------------------------+
| Profile Local Hub (`webjjonku _hub`)     |
| - Auth Engine (Magic / Bearer / OAuth)   |
| - Stateless Streamable HTTP Transport    |
| - 32 Native Tools + Hashline v2 + LSP    |
| - SnapCompact + SecretShield + Audit     |
+------------------------------------------+
           ^                     ^
    Unix Socket / IPC     Unix Socket / IPC
    (Dir A + Shell Env)   (Dir B + Shell Env)
           |                     |
   Terminal 1: `up`      Terminal 2: `up`
```

## Tools and optimizations

`webjjonku` registers 32 native tools across 8 categories. Every tool declares `destructiveHint: false` and `openWorldHint: false` on the wire and returns self-contained content.

| Category | Count | Tool names |
|----------|-------|------------|
| Workspace and context | 5 | `get_agent_brief`, `list_projects`, `set_project_root`, `get_environment`, `get_project_doc` |
| Filesystem, edit, and search | 8 | `read_file`, `batch_read`, `write_file`, `edit`, `list_directory`, `tree`, `glob`, `grep` |
| Semantic code intelligence | 1 | `lsp` |
| Shell execution | 2 | `exec_command`, `write_stdin` |
| Git and diff checkpoints | 5 | `git_status`, `git_log`, `show_diff`, `git_commit`, `git_push` |
| Memory, plan, and handoff | 6 | `recall`, `remember`, `update_memory_note`, `forget_memory_note`, `update_plan`, `session_handoff` |
| Progressive skills | 2 | `skills_list`, `skills_read` |
| Media, visual compaction, and time | 3 | `view_image`, `pack_to_frames`, `clock_curr_time` |

When multiple directories are attached, address files using alias prefixes (such as `frontend/src/app.ts`) or pass the optional `workspace` parameter on `exec_command` and `git_*` tools.

## Security

- **3-way scrypt-free authentication**:
  - **Magic Link (`/m/<key>/mcp`)**: 256-bit persistent key (`wjm_...`) or user-pinned static key (`>= 24` bytes), constant-time SHA-256 verification, `POST`-only JSON-RPC (`GET` returns `404` with `Referrer-Policy: no-referrer`), and automatic log path redaction (`/m/[REDACTED]/mcp`).
  - **Bearer token (`/mcp`)**: Constant-time verification against persistent `wjb_...` key or pinned static key.
  - **Lightweight OAuth 2.1 (`/mcp`, `/oauth/*`, `/.well-known/*`)**: RFC 9728, 8414, 7591, 7636 (PKCE S256), 8707, 7009, and 9700 refresh-family replay revocation with Gemini Web and ChatGPT Web redirect URI allowlists.
- **Per-directory environment isolation**: Each `webjjonku up` terminal's environment is held strictly in Hub memory for that mount, cleared immediately on detach, and scrubbed of `WEBJJONKU_*` secrets before entering subprocesses.
- **Kernel confinement and Secret Shield**: Go `*os.Root` atomic writes (including LSP edits), 16-hop symlink guards, sensitive OS path denylist filtered in both file reads and `grep`, `.git` write blocking under `--no-shell`, catastrophic shell command guardrails, and RE2 + truncated-PEM + dynamic static-key redaction.
- **Git email guardrails**: `git.allowedGitEmails` supports exact emails and `*@domain` patterns per profile.

## CLI reference

| Subcommand | Description |
|------------|-------------|
| `up [dir]` | Attach a directory (and its live shell env) to the profile Hub, auto-spawning the Hub if needed |
| `serve` | Run a persistent headless profile Hub in the foreground (`--root`, `--port`, `--relay`, etc.) |
| `status` | Show live Hub status (or offline persisted URLs), mounts, and active auth modes |
| `down` | Stop the profile's running Hub gracefully |
| `rotate-link` | Rotate persisted Magic Link, Bearer, and OAuth approval keys |
| `revoke` | Revoke all issued OAuth 2.1 access and refresh tokens |
| `config` | View or update profile configuration (`show`, `set-base-path`, `set-public-url`, `set-key`, `allowed-emails`, `relay`, `snap-mode`, bool toggles) |
| `doctor` | Verify runtime dependencies, config validity, profile resolution, and live Hub health |
| `relay` | Run the lightweight multi-profile WebSocket+Yamux relay server |

## Development

```bash
# Pure Go build
CGO_ENABLED=0 go build ./...

# Unit tests and race detector
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...

# Black-box E2E tests
CGO_ENABLED=0 go test -tags e2e -count=1 ./tests/e2e

# Static analysis
go vet ./...
```
