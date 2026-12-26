# WebJjonku

Connect several local repositories to one Model Context Protocol (MCP) endpoint.

Register the local server (the Hub) once in your HTTP MCP client. Run `webjjonku up` in each project. The client can then read `api/README.md` and `web/README.md` through the same endpoint.

- **Workspaces:** Each attached directory has an alias and a snapshot of its terminal's environment. Detach one directory without disconnecting the others.
- **Profiles:** Run separate Hubs for work and personal projects, each with its own settings, access keys, and Git email rules.
- **Control panel:** [`webjjonku-gui`](docs/en/gui.md) shows and changes every setting in a window or in your browser.
- **Tools:** The [32 built-in tools](docs/en/tools-and-hashline.md) cover files, search, edits, shell commands, Git, and project context.

Run this in a project directory after installation. The example shows only the first two output lines:

```bash
webjjonku up --profile work --name api --port 0 --read-only --no-shell --no-push
# webjjonku attached!
#   - Profile:     work (flag)
# Press Ctrl+C here to detach this directory.
```

[Install](#install) · [Quick start](#quick-start) · [Features](#features) · [Usage](#usage) · [Commands and options](#commands-and-options) · [Configuration](#configuration) · [Guides](#guides) · [Development](#development) · [License](#license)

## Install

[GitHub Releases](https://github.com/gosuda/webjjonku/releases) provides Linux, macOS, and Windows archives with SHA-256 checksums and build attestations. Extract the archive `webjjonku-<version>-<system>-<processor>` for your system and put the executable on your `PATH`. The archive `webjjonku-gui-...` has the [control panel](docs/en/gui.md#start-it). Releases up to v0.8.2 do not contain it.

To install a newer version later, run `webjjonku update`. The control panel offers its own updates.

For a source build, install Git and Go 1.27.5 or newer. Open Bash in the [source checkout](https://github.com/gosuda/webjjonku) beside `go.mod`:

```bash
mkdir -p "$HOME/.local/bin"
CGO_ENABLED=0 go build -o "$HOME/.local/bin/webjjonku" ./cmd/webjjonku
export PATH="$HOME/.local/bin:$PATH"
webjjonku --version
```

Use the same `PATH` in each new terminal. Git is required for repository operations. Search uses ripgrep (`rg`) when available and falls back to Go. Install a language server for the languages you want to navigate.

## Quick start

Start a local Hub in the directory you want to share. This example uses a free port and disables writes, shell commands, and Git pushes. If `demo` is already running, replace `demo` in every command below with the same unused profile name.

```bash
webjjonku up --profile demo --name api --port 0 --read-only --no-shell --no-push
```

Leave that terminal open. In a second terminal, check the same profile:

```bash
webjjonku status --profile demo
```

Check for `Status:     running` and `[api]` under `Mounts (1)`. Connect a local MCP client using the printed MCP URL with OAuth or Bearer authentication, or use the Magic Link with no separate authentication. Call `list_projects` to check the connection.

**Keep connection details private.** The Magic Link contains a key. The banner, `status`, and JSON output can include credentials. Do not paste them into a chat, issue, or screenshot.

Press `Ctrl+C` to detach `api`. After the last terminal disconnects, the Hub stops unless you used `--keep-hub` or saved a folder in it with `webjjonku-gui`. A Hub of `up --foreground` always stops with its own terminal. To stop the Hub and detach all projects immediately, run `webjjonku down --profile demo`.

## Features

- Search across repositories with `grep`. Results distinguish identical filenames on different mounts. `files_only` counts each displayed file once.
- Edit by line number and content tag. `edit` checks all sections before writing. If a later write fails, it attempts to restore earlier files and reports conflicts. Read any affected paths again before retrying.
- Compare a project against `HEAD` or a checkpoint with `show_diff`. The live diff card names the repository and file that produced the patch.
- Select a project per chat with `set_project_root`. A failed save leaves the previous selection in place. A chat can also request a detached Git worktree when writes are enabled.

## Usage

### Attach a second project

While `api` is attached, open another terminal in a different project and run:

```bash
webjjonku up --profile demo --name web
```

Both terminals now use the same Hub. Use `api/README.md` or `web/README.md` with `read_file`. If another mount's alias matches a file or directory inside the active project, the local entry takes precedence. Use the absolute path to disambiguate it. For `git_status`, `show_diff`, and `exec_command`, you can select a mount with the `workspace` argument.

### Connect a web client

Gemini Web and ChatGPT Web need an HTTPS endpoint they can reach. A loopback URL on your machine is not reachable from a hosted client. Choose a connection method before starting the Hub:

| Method | When to use it |
| --- | --- |
| Portal | Start with `--tunnel portal` for a dedicated HTTPS origin. The Hub downloads the official Portal program from GitHub. The owner of the Portal server must [approve your service](docs/en/cli-and-relay.md#the-portal-program). For your own server without certificates, there is an optional [Keyless](docs/en/cli-and-relay.md#keyless-a-portal-server-that-gives-no-certificates) mode. Use OAuth or Bearer authentication. Portal disables Magic Links. |
| Self-hosted relay | Run `webjjonku relay` behind HTTPS on your domain. See the [relay reference](docs/en/cli-and-relay.md) and [relay image](Dockerfile.relay). |
| Existing reverse proxy | Forward the configured path to the local Hub. Follow the [subpath setup](docs/en/getting-started.md), including the OAuth discovery route. |

Only enable `--trust-proxy` when every request passes through a trusted proxy that replaces or removes forwarding headers supplied by clients.

## Commands and options

| Command | What it does |
| --- | --- |
| `up [dir]` | Attach a directory, starting a background Hub if needed. Use `--name` to choose its alias. |
| `serve --root .` | Run a foreground Hub until you press `Ctrl+C`. |
| `status` / `doctor` | Show endpoints and mounts, or check local dependencies and Hub state. A healthy `doctor` result alone does not mean the Hub is running. |
| `down` | Stop the selected profile's Hub and detach its workspaces. |
| `config` | Inspect or change profile settings. Restart the Hub after changing its tunnel or relay. |
| `rotate-link` / `revoke` | Replace generated keys, or revoke issued OAuth tokens. Rotating keys does not revoke issued tokens. A pinned key blocks rotation. |
| `failures [id]` | List recent failures or inspect one by its full ID. |
| `relay` | Run the relay server for one or more profiles. |
| `update` | Install the newest official version. Use `--check` to only show it. |
| `license [module]` | Read bundled licenses. Use `license --list` to list components. |

Run `webjjonku up --help` for startup options. The default port is `3847`; `--port 0` requests a free one. A new Hub honors explicit overrides such as `--read-only=false`. Attaching to a running Hub does not change its settings.

## Configuration

WebJjonku chooses the profile in this order: `--profile`, `WEBJJONKU_PROFILE`, the nearest `.webjjonku-profile` file in the directory or its parents, then `default`. Use `--config-dir` to choose a base directory. The default profile uses `config.json` there. Named profiles use `profiles/<name>/config.json`.

A new profile permits writes, shell commands, and Git pushes by default. To save a restricted profile before attaching a project:

```bash
webjjonku --profile review config read-only true
webjjonku --profile review config shell false
webjjonku --profile review config git-push false
webjjonku --profile review doctor
```

`up` captures the terminal environment at attachment time. It removes WebJjonku's internal keys, but other developer credentials can remain available to tools. Output masking is not an access control. Attach only directories and environments you intend to share.

## Guides

| Topic | English | 한국어 |
| --- | --- | --- |
| Installation, profiles, and web clients | [Getting started](docs/en/getting-started.md) | [시작하기](docs/ko/getting-started.md) |
| Control panel in a window or a browser | [Control panel](docs/en/gui.md) | [관리 프로그램](docs/ko/gui.md) |
| Instructions for a connected assistant | [System prompts](docs/en/system-prompt.md) | [시스템 프롬프트](docs/ko/system-prompt.md) |
| Hub, authentication, and tunnels | [Architecture and security](docs/en/architecture-and-security.md) | [아키텍처 및 보안](docs/ko/architecture-and-security.md) |
| Tool arguments, file tags, and patch syntax | [Tools and Hashline v2](docs/en/tools-and-hashline.md) | [도구 및 Hashline v2](docs/ko/tools-and-hashline.md) |
| Flags, environment variables, and relay setup | [CLI and relay](docs/en/cli-and-relay.md) | [CLI 및 릴레이](docs/ko/cli-and-relay.md) |

## Development

From the source checkout, use the Go version in [go.mod](go.mod). The race detector requires cgo and a C compiler on a supported platform.

```bash
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=1 go test -race -count=1 ./...
CGO_ENABLED=0 go test -tags e2e -count=1 ./tests/e2e
```

The control panel is a module of its own. Run `go vet ./...` and `go test -count=1 ./...` in [gui](gui) too.

For reproducible release builds, see [repro-build.sh](scripts/repro-build.sh) and [verify-repro.sh](scripts/verify-repro.sh).

### Contributing

Create a branch, add a regression test for any behavior change, and run the checks above. If you change Go dependencies, run `go generate ./internal/licenses` to refresh the license bundle. Open a pull request describing the change and how you tested it.

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_LICENSES.txt) or run `webjjonku license` for the bundled licenses.