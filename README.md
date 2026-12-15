# webjjonku

Local Web MCP server in pure Go that attaches your working directories to Gemini Web, ChatGPT Web, and HTTP MCP clients over one persistent endpoint.

Most local MCP setups make you run a separate server per repository or re-register a connector every time you switch projects. `webjjonku` runs one background Hub per profile (`work`, `personal`, or `default`) and lets any terminal attach its directory and live shell environment on the fly. You register the endpoint once, then open and close project folders from normal shell tabs.

- **One endpoint, multiple repos**: Run `webjjonku up` in any terminal to attach a directory along with its live shell environment (`direnv`, `mise`, `GH_CONFIG_DIR`, `AWS_PROFILE`). Press `Ctrl-C` to detach just that folder.
- **Profile isolation**: Separate profiles keep ports, URL prefixes, auth keys, memory notes, audit logs, and allowed Git commit emails apart between work and personal setups.
- **Three ways to expose HTTPS**: Connect through a zero-server Portal tunnel (`--tunnel portal`), a self-hosted WebSocket+Yamux relay (`webjjonku relay`), or an existing reverse proxy (Caddy, Nginx, Tailscale Serve).
- **Single pure-Go binary**: Built with `CGO_ENABLED=0` and zero browser automation. Ships 32 native coding tools with atomic multi-file patching, inline LSP diagnostics, secret redaction, and Git diff checkpoints.

```bash
# Terminal 1: attach backend/ under the "work" profile
cd ~/work/backend && WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku up --profile work --relay https://relay.example.com/jjonku
# webjjonku attached!
#   - Profile:     work (flag)
#   - Workspace:   [backend] /Users/you/work/backend
#   - Relay:       https://relay.example.com/jjonku
#   - Magic Link:  https://relay.example.com/jjonku/work/m/wjm_.../mcp
#   - MCP URL:     https://relay.example.com/jjonku/work/mcp

# Terminal 2: attach frontend/ to the same Hub without changing your MCP URL
cd ~/work/frontend && webjjonku up --profile work
```

## Install

Requires Go 1.27+ when building from source:

```bash
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest
```

Or build from a local checkout:

```bash
git clone https://github.com/gosuda/webjjonku.git
cd webjjonku
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

Prebuilt binaries for Linux, macOS, and Windows are on GitHub Releases with SHA-256 checksums and SLSA provenance attestations.

## Quick start

1. Attach a project directory:

   ```bash
   cd /path/to/your-project
   webjjonku up
   ```

   This attaches to the profile Hub or starts it in the background. A new Hub listens on loopback using the saved port (default `3847`). To let the OS pick a free port, start it with `webjjonku up --port=0` and check `webjjonku status` for the address.

2. Open a second terminal in another repository and run `webjjonku up` again. Both folders are served under the same endpoint using their directory aliases (for example `backend/main.go` and `frontend/src/app.ts`). Closing a terminal detaches only that folder; closing the last terminal stops the Hub after a short idle grace period unless `--keep-hub` is set.

3. To connect from Gemini Web or ChatGPT Web, expose the Hub over HTTPS using one of the three options below.

## Exposing over HTTPS

1. **Portal (zero-server setup)**:

   ```bash
   webjjonku config tunnel portal
   webjjonku up
   ```

   Provisions a dedicated HTTPS origin per profile using Local TLS and serves OAuth 2.1 and Bearer auth at `/mcp` (Magic Link is disabled in Portal mode). Automatically picks a relay, keeps it sticky across restarts for a stable hostname, and fails over if the relay drops.

2. **Self-hosted relay (recommended for your own domain)**:

   Run `webjjonku relay` (or [Dockerfile.relay](Dockerfile.relay)) behind HTTPS on a public host, then save the relay URL once per profile:

   ```bash
   # On your public server (behind Caddy, Nginx, Fly.io, Cloud Run, etc.)
   WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku relay --listen :8080 --base-path /jjonku

   # On your local machine (saved to profile config)
   webjjonku --profile work config relay https://relay.example.com/jjonku "your-shared-secret"
   webjjonku --profile work up
   ```

   `webjjonku up` prints two endpoints:
   - **Magic Link URL** (`.../m/wjm_.../mcp`): paste into Gemini Web or ChatGPT Web Custom MCP Connector with No Auth.
   - **MCP URL** (`.../mcp`): use with OAuth 2.1 (enter the printed approval key on the consent page) or `Authorization: Bearer wjb_...`.

   Keep the entire Magic Link, Bearer key, OAuth approval key, and relay token private. Redact them before sharing terminal or JSON output. The plain MCP URL contains no key.

3. **Existing reverse proxy (Caddy, Nginx, or Tailscale Serve)**:

   Forward `/jjonku/work/*` to the Hub (by default `http://127.0.0.1:3847`) and save the public URL. Enable `--trust-proxy` only if all traffic passes through a trusted proxy that strips or overwrites client-supplied forwarding headers.

   ```bash
   webjjonku --profile work config set-base-path /jjonku
   webjjonku --profile work config set-public-url https://my.domain/jjonku/work
   ```

## Work and personal profiles

Drop a `.webjjonku-profile` file in a parent directory so every repository under it uses the right profile automatically:

```bash
echo work > ~/work/.webjjonku-profile
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

Profiles resolve in order: `--profile` flag, `WEBJJONKU_PROFILE`, nearest ancestor `.webjjonku-profile`, and finally `default`. Any `git_commit` whose effective Git email falls outside `git.allowedGitEmails` is rejected before committing.

## Built-in tools

`webjjonku` exposes 32 coding tools over MCP with workspace confinement (`*os.Root`), reversible secret redaction, line-hash atomic patching, inline LSP diagnostics, and live terminal logs in every `webjjonku up` tab. See [Tools and Hashline v2](docs/en/tools-and-hashline.md) for the full wire contract.

<details>
<summary>All 32 tools across 8 groups</summary>

| Group | Count | Tools |
|-------|-------|-------|
| Workspace and context | 5 | `get_agent_brief`, `list_projects`, `set_project_root`, `get_environment`, `get_project_doc` |
| Filesystem, edit, and search | 8 | `read_file`, `batch_read`, `write_file`, `edit`, `list_directory`, `tree`, `glob`, `grep` |
| Semantic code intelligence | 1 | `lsp` |
| Shell execution | 2 | `exec_command`, `write_stdin` |
| Git and diff checkpoints | 5 | `git_status`, `git_log`, `show_diff`, `git_commit`, `git_push` |
| Memory, plan, and handoff | 6 | `recall`, `remember`, `update_memory_note`, `forget_memory_note`, `update_plan`, `session_handoff` |
| Progressive skills | 2 | `skills_list`, `skills_read` |
| Media, visual compaction, and time | 3 | `view_image`, `pack_to_frames`, `clock_curr_time` |

</details>

## Commands

Global flags: `--config-dir <dir>`, `--profile <name>`, `--json`. Both `up` and `serve` accept `--verbose` (`-v`) for HTTP access logs and `--tunnel` to select a tunnel at startup.

| Subcommand | Purpose |
|------------|---------|
| `up [dir]` | Attach a directory and its shell environment to the profile Hub, starting the Hub if needed |
| `serve` | Run a persistent headless profile Hub in the foreground (`--root`, `--port`, `--tunnel`, `--relay`) |
| `status` | Show live Hub status, mounts, tunnel state, and endpoints (or persisted offline URLs) |
| `down` | Stop the profile's running Hub cleanly |
| `rotate-link` | Replace the Magic Link, Bearer, and OAuth approval keys unless a static key is pinned. Issued OAuth tokens stay valid |
| `revoke` | Revoke the profile's OAuth access and refresh tokens without changing its keys |
| `config` | View or edit profile settings, including `config tunnel <portal\|relay\|off> [url]` and `config watchdog-reminder <true\|false>` |
| `doctor` | Report dependencies, profile settings, and Hub state. In `doctor --json`, `status` is `healthy` if Git is on `PATH` and the config loads, otherwise `degraded`. Check `hub_running` separately |
| `failures [id]` | List recent failures with `webjjonku failures --json`, then pass a full 32-character `id` to `webjjonku failures <id>` for details |
| `license [module]` | Print embedded project, Go, and dependency licenses. Use `license --list` to list components |
| `relay` | Run the self-hosted multi-profile WebSocket+Yamux relay server |

## Configuration

The default profile stores `config.json` (mode `0600`) in the base configuration directory. Named profiles use `profiles/<name>/config.json` under it. Run `webjjonku doctor --json` to see the resolved `config_dir`. After changing the tunnel or relay, restart the Hub for that profile.

```bash
webjjonku config show
webjjonku config read-only true
webjjonku config shell false
webjjonku config secret-shield true
webjjonku config relay https://relay.example.com/jjonku
```

Use `--read-only`, `--no-shell`, and `--no-push` to restrict tool capabilities. `--no-secret-shield` disables secret masking in tool output; it does not restrict access.

Environment variables:

- `WEBJJONKU_CONFIG_DIR`: base directory when `--config-dir` is omitted. Without either, the platform default applies (typically `~/.config/webjjonku` on Linux and macOS, `%APPDATA%\webjjonku` on Windows).
- `WEBJJONKU_PROFILE`: profile name when `--profile` is omitted, ahead of `.webjjonku-profile`.
- `WEBJJONKU_KEY`: fallback for an unset `auth.staticKey` at Hub startup (at least 24 bytes). A pinned key serves as the Magic Link, Bearer, and OAuth approval key.
- `WEBJJONKU_RELAY_TOKEN`: fallback for an unset Hub `relay.token` and for the relay server's `--token`.
- `WEBJJONKU_RELAY_BASE_PATH` and `PORT`: relay server defaults when `--base-path` and `--listen` are omitted, respectively.
- `WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN`: optional CertSpotter API token for Portal certificate monitoring.

`webjjonku up` captures the terminal environment in Hub memory and removes internal variables such as `WEBJJONKU_KEY` and `WEBJJONKU_RELAY_TOKEN` before passing it to tools. Other developer credentials can remain available to tools. Detaching the mount discards its captured environment.

## Docs

Detailed guides in English and Korean live under `docs/`:

| Topic | English | Korean |
|-------|---------|--------|
| Installation, multi-attach, profiles, and Web MCP setup | [Getting started](docs/en/getting-started.md) | [시작하기](docs/ko/getting-started.md) |
| Gemini Web and ChatGPT Web system prompts | [System prompt guide](docs/en/system-prompt.md) | [시스템 프롬프트 가이드](docs/ko/system-prompt.md) |
| Hub architecture, auth, tunnels, and security | [Architecture and security](docs/en/architecture-and-security.md) | [아키텍처 및 보안](docs/ko/architecture-and-security.md) |
| 32 native tools, multi-mount routing, and Hashline v2 | [Tools and Hashline v2](docs/en/tools-and-hashline.md) | [도구 및 Hashline v2 레퍼런스](docs/ko/tools-and-hashline.md) |
| CLI subcommands, `config.json`, and relay server | [CLI and relay reference](docs/en/cli-and-relay.md) | [CLI 및 릴레이 레퍼런스](docs/ko/cli-and-relay.md) |

## Development

```bash
# Pure Go build and static analysis
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...

# Unit tests, race detector, and black-box E2E tests
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go test -tags e2e -count=1 ./tests/e2e
```

Reproducible release artifacts can be built and verified locally with [scripts/repro-build.sh](scripts/repro-build.sh) and [scripts/verify-repro.sh](scripts/verify-repro.sh). After changing Go module dependencies, run `go generate ./internal/licenses` so the embedded license bundle stays in sync.

Pull requests are welcome. Run the test suite above and include targeted tests for behavioral changes.

## License

MIT. See [LICENSE](LICENSE). Embedded Go standard library and third-party licenses are available via `webjjonku license` or [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt).
