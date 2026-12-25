# Getting started with WebJjonku

**WebJjonku** (`gosuda.org/webjjonku`) connects Gemini Web, ChatGPT Web, and HTTP MCP clients to local directories through one Hub per profile. It uses `github.com/modelcontextprotocol/go-sdk` (`v1.8.0`).

---

## Prerequisites and installation

- **WebJjonku**: Get an archive for Linux, macOS, or Windows from [GitHub Releases](https://github.com/gosuda/webjjonku/releases), or build it from source as below. Later, [`webjjonku update`](cli-and-relay.md#updates) installs a newer version.
- **Go**: `1.27.5` or newer for building from source (`CGO_ENABLED=0`).
- **Optional tools**:
  - `git` for repository status, diff, commit, push, and worktree creation.
  - `rg` (ripgrep) for content search (falls back to RE2 when absent).
  - Language servers (`gopls`, `typescript-language-server`, `rust-analyzer`, `pyright-langserver`, `clangd`) for inline LSP diagnostics and symbol navigation.

```bash
# Install directly from module path
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest

# Or build locally
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

---

## Multi-Attach workflow (`webjjonku up`)

Register the Hub URL once. Run `webjjonku` with the same profile in both terminals:

```bash
# Terminal 1
cd ~/projects/backend
webjjonku up

# Terminal 2
cd ~/projects/frontend
webjjonku up
```

Leave both terminals open. Run `webjjonku status` in a third terminal using the same profile to check the mounts.

1. If no Hub is running for the profile, Terminal 1 starts a detached `webjjonku _hub` process. It attaches `backend` through a `0600` Unix socket on macOS and Linux. Windows uses authenticated loopback TCP, as do macOS and Linux if the socket path is too long or the socket cannot listen.
2. Activate `direnv`, `mise`, or `nvm` first. The Hub captures the shell environment for `backend`, including `GH_CONFIG_DIR`, `GIT_CONFIG_GLOBAL`, and `PATH`. It removes designated internal `WEBJJONKU_*` variables. Tools can still use other credentials.
3. Terminal 2 attaches `frontend` with its own environment. It joins the running Hub without changing its startup settings.
4. Both directories use the same registered Magic Link or `/mcp` URL. Pressing `Ctrl-C` in Terminal 1 detaches only `backend`; `frontend` stays live. When the last terminal disconnects, the Hub stops after 5 seconds unless `--keep-hub` is passed. A Hub also keeps running after you save a folder in it with [`webjjonku-gui`](gui.md); run `webjjonku down` to stop it. A Hub of `up --foreground` always stops with its own terminal.

---

## Separating work and personal accounts (Profiles)

Profiles isolate endpoints, keys, config, memory, audit logs, and Git commit emails:

| Priority | Mechanism | Example |
|----------|-----------|---------|
| 1 | `--profile` flag | `webjjonku up --profile work` |
| 2 | `WEBJJONKU_PROFILE` env var | `export WEBJJONKU_PROFILE=work` |
| 3 | Upward `.webjjonku-profile` file | `echo work > ~/work/.webjjonku-profile` |
| 4 | Default | `default` |

Set `git.allowedGitEmails` per profile to restrict which Git email addresses the Hub accepts for commits:

```bash
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

---

## Connecting Gemini Web or ChatGPT Web

### Option A: Magic Link (recommended, zero login)

1. Expose your Hub over HTTPS (via reverse proxy or `webjjonku relay`). Portal disables Magic Links. Use OAuth or Bearer authentication with Portal.
2. Copy the printed **Magic Link** URL, for example:
   `https://my.domain/jjonku/work/m/wjm_.../mcp`
3. In Google Gemini Web or ChatGPT Web Custom MCP Connector settings, paste the Magic Link URL and select **No Auth**.
4. WebJjonku stores the key in `<configDir>/auth.json` (`0600`). The link stays the same across restarts only if the key, host, port, and URL path stay the same. You can also set your own static key (`>= 24` bytes) using `--key`, `WEBJJONKU_KEY`, or `webjjonku config set-key`.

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

`webjjonku` handles sub-path routing without a dedicated root subdomain:

```bash
webjjonku --profile work config set-base-path /jjonku
webjjonku --profile work config set-public-url https://my.domain/jjonku/work
webjjonku up --profile work
```

Forward `/jjonku/work/*` to `http://127.0.0.1:3847`, keeping the path intact. With OAuth 2.1 on a sub-path, also forward `/.well-known/oauth-protected-resource/jjonku/work/*` to the same upstream.

### Built-in lightweight relay (`webjjonku relay`)

Deploy the single binary (or [Dockerfile.relay](../../Dockerfile.relay)) on a small VPS or container host:

```bash
# Server
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku relay --listen :8080 --base-path /jjonku

# Local Hub
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku up --profile work --relay https://relay.example.com/jjonku
```

One relay can serve `work`, `personal`, and `default` over separate Yamux sessions on WebSocket.
