# webjjonku

Local Web MCP server in Pure Go that attaches your working directories to Gemini Web, ChatGPT Web, and HTTP MCP clients over one persistent endpoint.

Most local MCP setups make you run a separate server per repository or re-register a connector every time you switch projects. `webjjonku` runs one background Hub per profile (`work`, `personal`, or `default`) and lets any terminal attach its directory and live shell environment on the fly. You register the endpoint once, then open and close project folders from normal shell tabs.

- **Pure Go binary**: Built with Go 1.27.4 (`CGO_ENABLED=0`) and `github.com/modelcontextprotocol/go-sdk` v1.8.0, with zero CGo dependencies or browser automation.
- **Multi-Attach hubs**: Run `webjjonku up` in several directories at once. Each terminal keeps its own in-memory shell environment (`direnv`, `mise`, `GH_CONFIG_DIR`, `AWS_PROFILE`) and detaches on `Ctrl-C`.
- **Three exposure modes**: Reach your local Hub through a self-hosted WebSocket+Yamux relay (`webjjonku relay`), a reverse proxy sub-path (Caddy, Nginx, Tailscale Serve), or zero-server Portal Local TLS (`--tunnel portal` via `gosuda.org/portalite` v0.5.0).
- **32 native coding tools**: Hashline v2 atomic edits with boundary warnings and inline LSP diagnostics, spill-before-minimize artifacts (`artifact://N`), Git checkpoints, Secret Shield redaction, and Pure Go image frame packing (`pack_to_frames`).
- **Profile isolation**: Separate profiles isolate ports, URL prefixes, auth keys, audit logs, memory notes, and `git.allowedGitEmails` commit rules so work and personal identities stay apart.

```bash
# Terminal 1: attach backend/ under the "work" profile through your relay
cd ~/work/backend && WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku up --profile work --relay https://relay.example.com/jjonku
# webjjonku attached!
#   - Profile:     work (flag)
#   - Workspace:   [backend] /Users/you/work/backend
#   - Relay:       https://relay.example.com/jjonku
#   - Magic Link:  https://relay.example.com/jjonku/work/m/wjm_.../mcp
#   - MCP URL:     https://relay.example.com/jjonku/work/mcp

# Terminal 2: attach frontend/ to the same Hub without changing your Web MCP URL
cd ~/work/frontend && webjjonku up --profile work
```

Contents: [Install](#install) | [Quick start](#quick-start) | [Features](#features) | [Usage](#usage) | [Commands and options](#commands-and-options) | [Configuration](#configuration) | [Development](#development) | [License](#license)

## Install

Install with Go 1.27.4 or newer in Pure Go mode:

```bash
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest
```

Or build from a local checkout:

```bash
git clone https://github.com/gosuda/webjjonku.git
cd webjjonku
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

Verify the binary:

```bash
webjjonku --version
```

Prebuilt binaries for Linux, macOS, and Windows are published on GitHub Releases with SHA-256 checksums and SLSA v1.0 L2 provenance attestations.

## Quick start

1. Start the self-hosted relay on a public host behind HTTPS (Caddy, Nginx, Fly.io, Cloud Run, or [Dockerfile.relay](Dockerfile.relay)):

```bash
WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku relay --listen :8080 --base-path /jjonku
```

2. Attach your local project directory and connect the Hub to that relay:

```bash
cd /path/to/your-project
WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku up --relay https://relay.example.com/jjonku
```

The first `webjjonku up` starts the profile Hub in the background, opens an outbound WebSocket+Yamux tunnel to your relay, captures the terminal's shell environment (stripping `WEBJJONKU_*` internal secrets), and prints your endpoints:

- Magic Link URL (`https://relay.example.com/jjonku/default/m/wjm_.../mcp`): paste into Gemini Web or ChatGPT Web Custom MCP Connector with No Auth.
- MCP URL (`https://relay.example.com/jjonku/default/mcp`): use with OAuth 2.1 (enter the printed OAuth Key on the approval page) or `Authorization: Bearer wjb_...`.

To avoid passing flags every time, save the relay settings once with `webjjonku config relay https://relay.example.com/jjonku "your-shared-secret"`. If you only need a local endpoint (or already have a reverse proxy on the same host), run plain `webjjonku up` to listen on `http://127.0.0.1:3847`.

3. Open a second terminal in another repository and run `webjjonku up` again. Both directories show up under the same connector URL using their folder aliases (for example `backend/main.go` and `frontend/src/app.ts`). Closing a terminal detaches only that folder; closing the last terminal stops the Hub after a short idle grace period unless `--keep-hub` is set.

## Features

- Attach and detach local directories while the Hub keeps running, so you never have to edit connector URLs when switching repositories.
- Edit multiple files and create new ones (`[PATH#NEW]`) in one atomic Hashline v2 call, with `xxh32` snapshot tags, syntactic block anchors (`PUT N*:`), pure insertion directives (`PUT <N:`, `PUT >N:`), Myers stale-tag recovery, boundary warnings with dropped-line summaries, and inline LSP diagnostics.
- Keep model context compact using line selectors (`:50-120`, `:-80`, `:A-B,C-D`), parallel `batch_read` calls (up to 16 reads, greps, or globs), lossless `artifact://N` spill files, and Pure Go PNG frame packing (`pack_to_frames`).
- Authenticate with persistent 256-bit Magic Links (`POST`-only, `GET` returns 404 with `Referrer-Policy: no-referrer`), static Bearer tokens, or scrypt-free OAuth 2.1 (RFC 9728, 8414, 7591, 7636 PKCE S256, 8707, 7009, and 9700 replay revocation).
- Confine filesystem access through Go `*os.Root` with 16-hop symlink guards, sensitive OS path filtering, source-code-aware Secret Shield redaction with reversible edit placeholders, and per-profile Git commit email allowlists.
- Watch masked HTTP access logs, tool calls, Myers diffs, and LSP diagnostics directly in every `webjjonku up` or `webjjonku serve` terminal.

## Usage

### Separate work and personal profiles

Drop a `.webjjonku-profile` file in a parent directory so every project under it picks up the right profile automatically:

```bash
echo work > ~/work/.webjjonku-profile
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

Profiles resolve in order: `--profile` flag, `WEBJJONKU_PROFILE` environment variable, nearest ancestor `.webjjonku-profile`, and finally `default`. Any `git_commit` whose effective Git email falls outside `git.allowedGitEmails` is rejected before committing.

### Expose your Hub over HTTPS

Pick one of the three built-in exposure paths:

1. Self-hosted WebSocket+Yamux relay (recommended; `webjjonku relay` + [Dockerfile.relay](Dockerfile.relay)):

```bash
# On a public server behind TLS termination
WEBJJONKU_RELAY_TOKEN="your-shared-secret" webjjonku relay --listen :8080 --base-path /jjonku

# On your local machine (persisted per profile)
webjjonku --profile work config relay https://relay.example.com/jjonku "your-shared-secret"
webjjonku --profile work up
```

2. Existing reverse proxy (Caddy, Nginx, or Tailscale Serve):

Forward `/jjonku/work/*` to `http://127.0.0.1:3847` and save the public URL:

```bash
webjjonku --profile work config set-base-path /jjonku
webjjonku --profile work config set-public-url https://my.domain/jjonku/work
```

3. Portal Local TLS (optional zero-server-setup mode):

```bash
webjjonku config tunnel portal
webjjonku up
```

Portal provisions a dedicated HTTPS origin per profile using Local TLS and serves OAuth 2.1 and Bearer auth at `/mcp` (Magic Link is disabled in Portal mode). It selects a Local TLS-capable relay automatically, keeps a sticky relay across restarts for a stable hostname, fails over if the relay drops, and runs optional CAA/CT certificate monitoring (`certmon`) configurable via `--tunnel-opt`.

### Tool surface

`webjjonku` registers 32 native MCP tools across 8 groups:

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

### Documentation

Detailed guides live under `docs/` in English and Korean:

| Topic | English | Korean |
|-------|---------|--------|
| Installation, Multi-Attach, profiles, and Web MCP setup | [Getting started](docs/en/getting-started.md) | [시작하기](docs/ko/getting-started.md) |
| Gemini Web and ChatGPT Web system prompts | [System prompt guide](docs/en/system-prompt.md) | [시스템 프롬프트 가이드](docs/ko/system-prompt.md) |
| Hub architecture, auth, tunnels, and security | [Architecture and security](docs/en/architecture-and-security.md) | [아키텍처 및 보안](docs/ko/architecture-and-security.md) |
| 32 native tools, multi-mount routing, and Hashline v2 | [Tools and Hashline v2](docs/en/tools-and-hashline.md) | [도구 및 Hashline v2 레퍼런스](docs/ko/tools-and-hashline.md) |
| CLI subcommands, `config.json`, and relay server | [CLI and relay reference](docs/en/cli-and-relay.md) | [CLI 및 릴레이 레퍼런스](docs/ko/cli-and-relay.md) |

## Commands and options

Global flags: `--config-dir <dir>`, `--profile <name>`, `--json`.

| Subcommand | Purpose |
|------------|---------|
| `up [dir]` | Attach a directory and its shell environment to the profile Hub, starting the Hub if needed |
| `serve` | Run a persistent headless profile Hub in the foreground (`--root`, `--port`, `--tunnel`, `--relay`) |
| `status` | Show live Hub status, mounts, tunnel state, and endpoints (or offline persisted URLs) |
| `down` | Stop the profile's running Hub cleanly |
| `rotate-link` | Rotate persisted Magic Link, Bearer, and OAuth approval keys |
| `revoke` | Revoke all issued OAuth 2.1 access and refresh tokens |
| `config` | Inspect or change profile settings (`show`, `tunnel`, `relay`, `allowed-emails`, `set-base-path`, `set-public-url`, `set-key`, `snap-mode`, and boolean toggles) |
| `doctor` | Check `git`, `rg`, LSP binaries, config validity, Portal identity permissions, and live Hub state |
| `failures` | Inspect or clear recorded runtime, auth, relay, and tool failure records |
| `license` | Print embedded Go standard library and third-party module licenses |
| `relay` | Run the self-hosted multi-profile WebSocket+Yamux relay server |

## Configuration

Each profile stores its settings in `config.json` (mode `0600`) inside the profile directory (`~/.config/webjjonku` for `default`, or `~/.config/webjjonku/profiles/<name>`). Key runtime options can be patched live with `webjjonku config`:

```bash
webjjonku config show
webjjonku config read-only true
webjjonku config shell false
webjjonku config secret-shield true
webjjonku config relay https://relay.example.com/jjonku
```

Environment variables:

- `WEBJJONKU_PROFILE`: default profile name (overridden by `--profile`).
- `WEBJJONKU_KEY`: static Magic Link and Bearer key (at least 24 bytes).
- `WEBJJONKU_RELAY_TOKEN`: shared secret for `webjjonku relay` and `--relay`.
- `WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN`: optional CertSpotter API token for Portal CT monitoring (scrubbed from tool subprocesses and masked by Secret Shield).

All `WEBJJONKU_*` variables are scrubbed before spawning tool subprocesses. Each `webjjonku up` mount holds its captured terminal environment strictly in Hub memory and wipes it immediately on detach.

## Development

Build and run the full local check suite:

```bash
# Pure Go build and static analysis
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...

# Unit tests and race detector
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...

# Black-box E2E tests
CGO_ENABLED=0 go test -tags e2e -count=1 ./tests/e2e
```

Reproducible release artifacts can be built and verified locally with [scripts/repro-build.sh](scripts/repro-build.sh) and [scripts/verify-repro.sh](scripts/verify-repro.sh):

```bash
./scripts/repro-build.sh
./scripts/verify-repro.sh
```

After changing Go module dependencies, regenerate the embedded license bundle so `webjjonku license` and `internal/licenses` tests stay in sync:

```bash
go generate ./internal/licenses
```

### Contributing

1. Fork the repository and create a topic branch from `main`.
2. Add or update targeted tests for every behavioral change or bug fix.
3. Run `gofmt -l .`, `go vet ./...`, `CGO_ENABLED=0 go test -count=1 ./...`, `go test -race -count=1 ./...`, and `CGO_ENABLED=0 go test -tags e2e -count=1 ./tests/e2e`.
4. Open a pull request describing the change and test results.

## License

MIT License. See [LICENSE](LICENSE) for full terms. Third-party and Go standard library licenses are embedded in the binary and available via `webjjonku license` or [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt).
