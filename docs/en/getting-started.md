# Getting started with WebJjonku

**WebJjonku** (`gosuda.org/webjjonku`) is a Pure Go (`1.27.5`, `CGO_ENABLED=0`) Web MCP server built on `github.com/modelcontextprotocol/go-sdk` (`v1.8.0`). It connects multiple local developer workspaces to Google Gemini Web, ChatGPT Web, and HTTP MCP clients with persistent URLs, isolated profiles, and per-directory shell environments.

---

## Prerequisites and installation

- **Go**: `1.27.5` or newer for building from source (`CGO_ENABLED=0`).
- **Optional runtime companions**:
  - `git` for repository status, diff, commit, push, and worktree creation.
  - `rg` (ripgrep) for fast content search (falls back to Pure Go RE2 when absent).
  - Language servers (`gopls`, `typescript-language-server`, `rust-analyzer`, `pyright-langserver`, `clangd`) for inline LSP diagnostics and symbol navigation.

```bash
# Install directly from module path
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest

# Or build locally
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

---

## Multi-Attach workflow (`webjjonku up`)

Instead of registering a separate Web MCP connector for every repository, `webjjonku` runs one local Hub per profile and lets multiple terminal tabs attach directories dynamically:

```bash
# Terminal 1
cd ~/projects/backend
webjjonku up

# Terminal 2
cd ~/projects/frontend
webjjonku up
```

What happens under the hood:

1. Terminal 1 sees no Hub running for the active profile, spawns a detached `webjjonku _hub` daemon, and attaches `backend` over a local IPC socket (`0600` Unix socket on macOS/Linux, authenticated loopback TCP on Windows).
2. Terminal 1 sends its current shell environment (captured after `direnv`, `mise`, `nvm`, `GH_CONFIG_DIR`, `GIT_CONFIG_GLOBAL`, etc. have already activated, with `WEBJJONKU_*` internal variables scrubbed) so every tool call inside `backend` runs with the exact credentials and PATH of that terminal.
3. Terminal 2 detects the running Hub and attaches `frontend` with its own isolated shell environment.
4. Both directories are served under the exact same registered Magic Link or `/mcp` URL. Pressing `Ctrl-C` in Terminal 1 detaches only `backend` while `frontend` stays live. When the last terminal disconnects, the Hub stops automatically after 5 seconds (unless `--keep-hub` is passed).

---

## Separating work and personal accounts (Profiles)

Profiles isolate endpoints, keys, config, memory, audit logs, and Git commit emails completely:

| Priority | Mechanism | Example |
|----------|-----------|---------|
| 1 | `--profile` flag | `webjjonku up --profile work` |
| 2 | `WEBJJONKU_PROFILE` env var | `export WEBJJONKU_PROFILE=work` |
| 3 | Upward `.webjjonku-profile` file | `echo work > ~/work/.webjjonku-profile` |
| 4 | Default | `default` |

Configure strict `git.allowedGitEmails` per profile so work and personal commits can never cross:

```bash
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

---

## Connecting Gemini Web or ChatGPT Web

### Option A: Magic Link (recommended, zero login)

1. Expose your Hub over HTTPS (via reverse proxy or `webjjonku relay`).
2. Copy the printed **Magic Link** URL, for example:
   `https://my.domain/jjonku/work/m/wjm_.../mcp`
3. In Google Gemini Web or ChatGPT Web Custom MCP Connector settings, paste the Magic Link URL and select **No Auth**.
4. The key is persisted in `<configDir>/auth.json` (`0600`) so the URL remains identical across restarts. You can also pin your own static key (`>= 24` bytes) using `--key`, `WEBJJONKU_KEY`, or `webjjonku config set-key`.

### Option B: Lightweight OAuth 2.1 (no scrypt)

1. Paste the standard **MCP URL** (`https://my.domain/jjonku/work/mcp`) and select **OAuth**.
2. The web client performs RFC 9728 / RFC 8414 discovery and Dynamic Client Registration (`POST /oauth/register`).
3. Approve the consent screen using the persistent **OAuth Key** (`wjk_...`) printed by `webjjonku up`.

### Option C: Static Bearer token

For HTTP MCP clients or API gateways that support custom headers, send:

```text
POST https://my.domain/jjonku/work/mcp
Authorization: Bearer wjb_...
```

---

## Exposing your local Hub over HTTPS

### Reverse proxy sub-path (Caddy, Nginx, Tailscale Serve)

`webjjonku` handles sub-path routing natively without requiring a dedicated root subdomain:

```bash
webjjonku --profile work config set-base-path /jjonku
webjjonku --profile work config set-public-url https://my.domain/jjonku/work
webjjonku up --profile work
```

Point your reverse proxy to forward `/jjonku/work/*` to `http://127.0.0.1:3847` (keeping the path intact). If using OAuth 2.1 on a sub-path, also forward `/.well-known/oauth-protected-resource/jjonku/work/*` to the same upstream.

### Built-in lightweight relay (`webjjonku relay`)

Deploy the single binary (or [Dockerfile.relay](../../Dockerfile.relay)) on any small VPS or container host:

```bash
# Server
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku relay --listen :8080 --base-path /jjonku

# Local Hub
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku up --profile work --relay https://relay.example.com/jjonku
```

A single relay server can route multiple isolated profiles (`work`, `personal`, `default`) simultaneously over multiplexed Yamux-over-WebSocket tunnels.
