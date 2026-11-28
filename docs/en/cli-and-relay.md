# CLI and Relay reference

This reference documents every v2 CLI subcommand, `config.json` schema and defaults, environment variables, and deploying the lightweight relay server with `Dockerfile.relay`.

---

## CLI subcommands

### Global flags

| Flag | Description |
|------|-------------|
| `--config-dir <dir>` | Custom base configuration directory |
| `--profile <name>` | Profile name (overrides `WEBJJONKU_PROFILE` and `.webjjonku-profile`) |
| `--json` | Emit structured JSON output |
| `--version` | Print binary version and commit |

### Commands

| Command | Description |
|---------|-------------|
| `webjjonku up [dir]` | Attach `dir` (default: cwd) and its live shell environment to the profile Hub, spawning a background Hub automatically if offline |
| `webjjonku serve` | Run a persistent headless profile Hub in the foreground (`--root` pre-mounts directories) |
| `webjjonku status` | Show live Hub status, mounted directories, and Magic Link / MCP URLs (or persisted offline URLs) |
| `webjjonku down` | Gracefully stop the running Hub for the resolved profile |
| `webjjonku rotate-link` | Rotate persisted Magic Link (`wjm_`), Bearer (`wjb_`), and OAuth approval (`wjk_`) keys (disabled while `staticKey` is pinned) |
| `webjjonku revoke` | Revoke all issued OAuth 2.1 access and refresh tokens (live via Hub IPC or offline) |
| `webjjonku config <subcmd>` | View or mutate profile settings (live via Hub IPC or offline atomic save) |
| `webjjonku doctor` | Check runtime dependencies, config validity, profile resolution, and Hub liveness (`healthy` or `degraded`) |
| `webjjonku relay` | Run the lightweight multi-profile WebSocket+Yamux relay server |

### Hub startup flags (`up`, `serve`)

- `--name <alias>` (`up` only): Short workspace alias (defaults to directory basename).
- `--foreground` (`up` only): Run the Hub in the current process instead of spawning a detached background Hub.
- `--port <int>`: Local MCP HTTP port (default `3847`).
- `--base-path <path>`: Reverse-proxy sub-path prefix (for example `/jjonku`).
- `--public-url <url>`: External HTTPS base URL (for example `https://my.domain/jjonku/work`).
- `--key <secret>`: Pin a static Magic Link / Bearer key (`>= 24` bytes; or use `WEBJJONKU_KEY`).
- `--relay <url>`: Outbound relay server URL (for example `https://relay.example.com/jjonku`).
- `--relay-token <token>`: Shared relay token (or use `WEBJJONKU_RELAY_TOKEN`).
- `--trust-proxy`: Trust `X-Forwarded-For` / `X-Real-IP` headers for rate limiting.
- `--read-only`, `--no-shell`, `--no-push`, `--no-secret-shield`: Capability overrides.
- `--keep-hub`: Keep the profile Hub running after all attached terminals disconnect.

### `webjjonku config` subcommands

- `config show` (alias `get`)
- `config set-base-path <path>`
- `config set-public-url <url>`
- `config set-key <secret>` (`""` clears pinned static key)
- `config allowed-emails <email1,email2,...>` (`""` clears allowlist; supports exact emails and `*@domain`)
- `config relay <url> [token]` (`""` clears relay config)
- `config snap-mode <mcp_image|file_only>`
- Boolean toggles: `read-only`, `shell`, `git-push`, `secret-shield`, `keep-awake`, `force-read-only`, `trust-proxy`

---

## `config.json` defaults

```json
{
  "port": 3847,
  "basePath": "",
  "publicUrl": "",
  "trustProxy": false,
  "roots": [],
  "activeRoot": "",
  "allowWrite": true,
  "allowShell": true,
  "git": {
    "allowPush": true,
    "allowedGitEmails": []
  },
  "shieldSecrets": true,
  "forceReadOnlyAnnotations": false,
  "keepAwake": true,
  "auth": {
    "magicLinkEnabled": true,
    "bearerEnabled": true,
    "oauthEnabled": true,
    "extraRedirectHosts": []
  },
  "relay": {},
  "snapCompact": {
    "enabled": true,
    "mode": "mcp_image",
    "frameSize": 2048,
    "minTokens": 3000,
    "minSavingsPct": 10
  }
}
```

---

## Environment variables

| Variable | Purpose |
|----------|---------|
| `WEBJJONKU_PROFILE` | Default profile name when `--profile` is omitted |
| `WEBJJONKU_KEY` | Static Magic Link / Bearer key (`>= 24` bytes); scrubbed from tool subprocesses |
| `WEBJJONKU_RELAY_TOKEN` | Shared auth token for `webjjonku relay` server and Hub `--relay` clients; scrubbed from tool subprocesses |
| `WEBJJONKU_RELAY_BASE_PATH` | Default `--base-path` for `webjjonku relay` |
| `PORT` | Fallback listen port for `webjjonku relay` when `--listen` is not explicitly passed |

---

## Deploying `webjjonku relay` with `Dockerfile.relay`

Build and run the dedicated multi-stage Pure Go container image (`gcr.io/distroless/static-debian12:nonroot`):

```bash
docker build -f Dockerfile.relay -t webjjonku-relay:latest .

docker run --rm -p 8080:8080 \
  -e WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  -e WEBJJONKU_RELAY_BASE_PATH="/jjonku" \
  webjjonku-relay:latest
```

Place any TLS-terminating reverse proxy (Caddy, Nginx, Fly.io, Cloud Run, Cloudflare) in front of `:8080`. Health checks are served at `GET <basePath>/healthz`.
