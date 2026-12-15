# Architecture and security reference

Each profile runs one local Hub. Terminals attach directories over IPC. MCP clients send requests over Streamable HTTP (`internal/transport`), directly or through a relay (`internal/relay`). The Hub checks access (`internal/auth`) before a tool runs.

---

## Profile Hub and Multi-Attach IPC

Each profile (`default`, `work`, `personal`, etc.) runs at most one local Hub process coordinated by `gofrs/flock` and an atomic `0600` `instance.lock` file (`internal/lock`):

- **Config isolation**: Named profiles store their `config.json`, `auth.json`, `instance.lock`, `hub.sock`, memory notes, and audit logs under `<baseConfigDir>/profiles/<profile>/` (`0700`).
- **Local IPC (`internal/hub`)**:
  - Unix (`darwin`, `linux`): `0600` Unix domain socket `<configDir>/hub.sock` (loopback TCP if the path exceeds the OS `sun_path` limit or the socket cannot start listening).
  - Windows: ephemeral `127.0.0.1:0` loopback TCP listener.
  - Every IPC request must carry the 64-hex-character `ipcToken` from `instance.lock` (verified in constant time).
- **Per-directory shell environments**: `webjjonku up` sends a filtered snapshot of `os.Environ()` over local IPC. The Hub keeps it in memory in `workspace.Mount.Env` and excludes it from JSON. `EnvForPath` selects the environment for the target path. `DetachMount` clears the stored copy on disconnect.

---

## Transport and 3-way authentication

`internal/transport` uses `github.com/modelcontextprotocol/go-sdk` (`v1.8.0`) for stateless Streamable HTTP. It serves TCP or a custom `net.Listener` (`StartWithListener` / `ServeListener`). JSON-RPC requests have a `2 MiB` body limit. Per-client rate limits use `X-Forwarded-For` and `X-Real-IP` only with `--trust-proxy`.

### 1. Magic Link (`/m/<key>/mcp`)

- Default zero-login path for Gemini Web and ChatGPT Web Custom MCP Connectors ("No Auth").
- Uses a persistent 256-bit `wjm_...` key stored in `0600` `auth.json`, or a user-pinned `auth.staticKey` (`>= 24` bytes).
- Verified via constant-time SHA-256 digest comparison (`crypto/subtle`).
- `POST`-only for JSON-RPC. `GET` and invalid keys return `404 Not Found` with `Referrer-Policy: no-referrer` and `Cache-Control: no-store`.

### 2. Static Bearer token (`/mcp`)

- Accepts `Authorization: Bearer <wjb_...>` (or pinned `auth.staticKey`) on `POST <basePath>/mcp`.

### 3. Lightweight OAuth 2.1 (`/mcp`, `/oauth/*`, `/.well-known/*`)

- The authentication code uses the Go standard library (`crypto/sha256`, `crypto/rand`, `crypto/subtle`). It does not use `scrypt` or import `golang.org/x/crypto` directly.
- Implements RFC 9728 (including root-level sub-path forwarding `/.well-known/oauth-protected-resource<basePath>/mcp`), RFC 8414, RFC 7591 (DCR), RFC 7636 (PKCE `S256`), RFC 8707 (resource binding), RFC 7009 (`/oauth/revoke`), and RFC 9700 (refresh-token family replay revocation).
- Redirect URI allowlist covers Google Gemini Web (`oauth-redirect*.googleusercontent.com`, `vertexaisearch.cloud.google.com`), ChatGPT Web (`chatgpt.com`, `chat.openai.com`), loopback HTTP, and `auth.extraRedirectHosts`.
- Consent page uses a persistent `wjk_...` approval key (or pinned static key), strict CSP (`default-src 'none'`, `base-uri 'none'`, `frame-ancestors 'none'`, omitting `form-action` so browsers allow post-submit OAuth callback redirects), an explicit relative form `action`, and `csrf_token` protection.

---

## Lightweight relay (`internal/relay`)

`webjjonku relay` proxies HTTP requests over Yamux. It keeps live profile sessions in memory:

- Hubs authenticate to `GET <basePath>/_relay/connect?profile=<name>` using `Authorization: Bearer <relayToken>` (constant-time SHA-256 comparison).
- Each profile maintains a multiplexed `hashicorp/yamux` session over `gorilla/websocket` binary frames with 15-second keepalives and exponential backoff reconnects (`1s..15s`).
- External requests to `<basePath>/<profile>/*` (and `<basePath>/*` for `default`) are proxied to the Hub's `transport.Server.ServeListener(session)`.
- Offline profiles immediately return HTTP `503 Service Unavailable` (`hub_offline`) with `Retry-After: 5`.
- `relay.SanitizePath` redacts `/m/<secret>/` to `/m/[REDACTED]/` in relay path logs.

---

## Ten-step tool middleware pipeline

`internal/mcpserver` handles these tasks during a tool call. Some depend on the tool and its result:

1. Panic recovery with unique `call_id`.
2. Mode gate (`allowWrite`, `allowShell`, `git.allowPush`).
3. Tool call loop guard (32-entry repetition detector).
4. Workspace resolution and pre-mutation Git diff checkpoint (using the mount's captured shell environment).
5. Typed tool execution and file operation tracking.
6. Inline post-edit LSP diagnostics (`DiagnosticsLedger`) and Go syntax checks with `go/parser`.
7. Spill-before-minimize artifacts (`artifact://N`) and command output minimizers.
8. Output limits that preserve UTF-8 characters, and reminders about unfinished plans.
9. Secret Shield redaction (RE2 patterns + truncated PEM detection + `wjm_`/`wjb_`/`wjk_`/`wja_`/`wjr_`/`wjsec_` prefixes + dynamic registration of custom `staticKey`).
10. Rotated `0600` JSONL audit logging and compact event broadcast to attached `webjjonku up` terminals.

---

## Confinement, Git guardrails, and subprocess hygiene

- **Kernel `*os.Root` confinement**: File reads, atomic file writes, Hashline edits, and LSP `rename`/`code_actions` edits run only through `*os.Root` with 16-hop symlink guards and write-policy validators.
- **OS sensitive path denylist**: Blocks `.ssh`, `.gnupg`, `.aws`, `.kube`, `.docker`, `.npmrc`, `.netrc`, `.git-credentials`, OS keychains, browser credential stores, `/etc/shadow`, `/etc/sudoers`, `System32\config`, and WebJjonku's own config directory in direct reads and `grep` (`rg` and Go RE2).
- **`--no-shell` Git protection**: Blocks writing `.git` itself as well as `.git/hooks/*`, `.git/config`, and `.gitmodules` whenever `allowShell` is false.
- **Git email guardrails**: `git_commit` resolves effective identity (`GIT_AUTHOR_EMAIL` or repo/mount git config) and enforces `git.allowedGitEmails` (exact match or `*@domain` wildcard).
- **Subprocess environment scrubbing**: `security.ScrubEnv` strips `WEBJJONKU_PIN`, `WEBJJONKU_KEY`, `WEBJJONKU_RELAY_TOKEN`, `WEBJJONKU_CONFIG_DIR`, `WEBJJONKU_IPC_TOKEN`, `WEBJJONKU_SERVICE_MODE`, `WEBJJONKU_OAUTH_*`, and `WEBJJONKU_INTERNAL_*` while keeping developer tools and directory-scoped credentials intact.
