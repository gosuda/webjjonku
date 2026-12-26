# CLI and Relay reference

Use `webjjonku config` to change the selected profile. This page lists its `config.json` defaults, environment variables, and the `Dockerfile.relay` deployment commands.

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
| `webjjonku up [dir]` | Attach `dir` (the current directory by default) and a snapshot of its shell environment. Start the profile Hub if needed |
| `webjjonku serve` | Run a persistent headless profile Hub in the foreground (`--root` pre-mounts directories) |
| `webjjonku status` | Show the running Hub's mounts and endpoints, or derive offline URLs from the saved profile. Offline status cannot report a port chosen at startup |
| `webjjonku down` | Gracefully stop the running Hub for the resolved profile |
| `webjjonku rotate-link` | Replace the generated Magic Link (`wjm_`), Bearer (`wjb_`), and OAuth approval (`wjk_`) keys. This does not revoke issued OAuth tokens |
| `webjjonku revoke` | Revoke all OAuth access and refresh tokens for the profile without changing its keys |
| `webjjonku config <subcmd>` | View or change profile settings through the running Hub or offline |
| `webjjonku doctor` | Report local dependencies, config validity, profile resolution, and Hub state |
| `webjjonku failures [id]` | List recent failures for the profile or inspect one record by ID |
| `webjjonku update` | Install the newest official version of this program. `--check` only shows it. See [Updates](#updates) |
| `webjjonku license [module]` | Print embedded project, Go, and dependency licenses. `--list` (`-l`) lists components without license text. Alias: `licenses` |
| `webjjonku relay` | Run the multi-profile WebSocket+Yamux relay server |

The plain MCP URL requires authentication. The Magic Link contains its own key. Keep the entire link, Bearer key, OAuth approval key, and relay token out of shared logs and screenshots, including JSON and `config show` output. A pinned `auth.staticKey` replaces all three generated keys and blocks `rotate-link`. To return to generated keys, clear the pin with `webjjonku config set-key ""`, remove any `--key` or `WEBJJONKU_KEY` setting, and restart the Hub.

### Diagnostics

In `webjjonku doctor --json`, `status` is `healthy` when Git is on the local `PATH` and the profile config loads, otherwise `degraded`. Check `hub_running` separately. An offline Hub or a missing `rg` or language server does not change `status`.

Run `webjjonku failures --json` to list the newest records first. Copy the full 32-digit hexadecimal `id` (not the fingerprint) into `webjjonku failures <id>` for details. The list accepts `--limit <n>` (default 25, maximum 100) and `--class <class>` (`panic`, `tool_internal`, `relay`, `auth`, or `runtime`).

### Hub startup flags (`up`, `serve`)

Set the port and tunnel when starting the Hub. A new background Hub honors explicit boolean values such as `--read-only=false`. Attaching with `up` leaves a running Hub's settings unchanged.

- `--name <alias>` (`up` only): Short workspace alias (defaults to directory basename).
- `--foreground` (`up` only): Run the Hub in the current process instead of spawning a detached background Hub.
- `--root <dir>` (`serve` only): Pre-mount a workspace. Repeat for multiple directories.
- `--verbose` (`-v`): Include HTTP access logs for successful tool calls and health checks.
- `--port <int>`: Omit to use the saved port (default `3847`). `--port=0` lets the OS assign a free port at startup. Check `webjjonku status` for the bound port. The saved `port` must be between 1 and 65535.
- `--base-path <path>`: Reverse-proxy sub-path prefix (for example `/jjonku`). A path made entirely of slashes sets no prefix. With a relay, the Hub then uses the relay URL's path.
- `--public-url <url>`: External HTTPS base URL (for example `https://my.domain/jjonku/work`). A host with no path uses the mounted route, including the profile prefix where applicable. An explicit path takes precedence.
- `--key <secret>`: Pin one key for Magic Link, Bearer, and OAuth approval (at least 24 bytes).
- `--tunnel <spec>`: Select `portal`, `portal=https://s-h.day`, `relay=https://relay.example.com/jjonku`, or `off`. With a saved relay URL, `--tunnel relay` reuses it. Portal disables Magic Link.
- `--relay <url>`: Outbound relay server URL (for example `https://relay.example.com/jjonku`).
- `--relay-token <token>`: Shared relay token (or use `WEBJJONKU_RELAY_TOKEN`).
- `--trust-proxy`: Use forwarded client identity for rate limiting. Enable only when a trusted proxy handles all requests and strips or overwrites client-supplied identity headers such as `X-Forwarded-For` and `X-Real-IP`.
- `--read-only`, `--no-shell`, `--no-push`: Restrict write tools, shell execution, and Git push, respectively. `--read-only` alone does not disable the shell.
- `--no-secret-shield`: Disable secret masking in tool output. This does not restrict tool permissions.
- `--keep-hub`: Keep the background Hub running after all attached terminals disconnect. `serve` already stays running.

### The Portal program

With `--tunnel portal`, the Hub connects through the official [Portal program](https://github.com/gosuda/portal-tunnel), which is not part of `webjjonku`. When the Hub starts, it chooses an official release on GitHub. If this computer does not have that version, the Hub downloads it (about 35 MB) and runs it only if it matches the published SHA-256 checksum. For v2.8.0 and v2.9.0, that checksum must also be the one that WebJjonku was tested with. An official `portal` on your `PATH` with the same checksum is copied instead.

- **Location:** `webjjonku/portal/<system>/<version>` in the cache directory of your account (`%LocalAppData%` on Windows, `~/.cache` on Linux, `~/Library/Caches` on macOS). All profiles share it. `webjjonku doctor` shows the versions.
- **Version with a server that you named** (`--tunnel portal=<url>` or `config tunnel portal <url>`): The version that this server runs, from v2.8.0. The Hub asks the server each time it connects, so it also follows an update of the server. If the server runs a version that this Hub cannot use, or one without an official release, the next rule applies.
- **Version with a public server:** The newest release with major version 2. A new major version needs a newer `webjjonku`. A running Hub looks again when it has to reconnect, at most once a day, or once an hour after a failed check. To update now, restart the Hub.
- **Old versions:** A version that no profile used for 30 days is removed after a later download.
- **Without GitHub, or on a slow connection:** The Hub uses the version on this computer, also when an update takes longer than 2 minutes. If there is none, it keeps trying, and `webjjonku failures` shows the reason.
- **Address:** Your public address contains the name of the Portal server. So if that server stops answering, a running Hub waits for it and keeps the address. If you did not name a server yourself, the Hub can move to another public server when it has to start the connection again, for example after a restart of the Hub. The address then changes. To prevent this, name a server.
- **Systems:** Windows, macOS, and Linux on amd64 and arm64.
- **Encryption:** The certificate and its key stay on this computer, so the Portal server cannot read the traffic. The server must support this (Local TLS). Only [Keyless](#keyless-a-portal-server-that-gives-no-certificates) is different.
- **Approval of the server owner:** The server also has to issue the certificate, and Portal servers do that only for a service that their owner approved. This is also true for public servers, and many of them issue none. While the Hub waits for it, `webjjonku status` shows `pending_approval`. After the approval, the Hub connects by itself within an hour, or at once if you restart it. If you run the Portal server yourself, set `TENANT_CERTIFICATES=true` there and approve the service.
- **Certificate monitor:** The Portal program does it now. The variable `WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN` of earlier versions has no effect.

### Keyless: a Portal server that gives no certificates

Keyless is for your own Portal server, or one whose owner you trust, if it gives no certificates. It is off by default, and you must name the server:

```bash
webjjonku config tunnel portal https://portal.example.com --tunnel-opt portal.keyless=true
```

`portal.keyless=false` turns it off. In the control panel, the switch **Keyless connection** is on the page **Remote access**, in **Options for Portal**. Restart the Hub after a change.

- **Trust:** The server holds the key of the certificate. An honest server passes the encrypted traffic on to this computer without reading it. But its owner could pretend to be your Hub, and read everything that apps send, also your access key.
- **Test:** About once a minute, the Portal program tests whether the server decrypts the traffic. If it does, the Hub closes the connection and does not open it again until its next start. `webjjonku failures` shows the reason. Then use another server, replace your keys with `webjjonku rotate-link`, and end all sign-ins with `webjjonku revoke`. The test is no proof: a server that decrypts only some connections can pass it.
- **Approval:** The server needs no `TENANT_CERTIFICATES=true`, and nobody approves a certificate. If the server also checks each computer, its owner must still allow yours.
- **Address:** `https://<name>.<server>`. The Hub makes a random name once and keeps it for the profile, so the address stays the same. To choose the name, add `--tunnel-opt portal.service=<name>`. A name works for only one computer at a time.
- **Not used:** With your own certificate files, the certificate stays on this computer, and Keyless has no effect. The certificate monitor does not watch a Keyless address.

### Updates

`webjjonku update` replaces this program with the newest [official release](https://github.com/gosuda/webjjonku/releases). `webjjonku update --check` only shows the newest version. The CLI never looks for updates by itself. The control panel does, see [its updates](gui.md#updates).

- **Checks before the change:** The command compares the download with the SHA-256 checksum of the release, and starts the new program once. If one of them fails, the old program stays. The checksum comes from GitHub over HTTPS. To also prove how the file was built, download the archive yourself and use the `gh attestation verify` command from the release notes.
- **Running Hubs:** A Hub keeps its version until it stops. The command lists each profile with an older Hub. Run `webjjonku down --profile <name>`, and then `webjjonku up` again in its folders, with the same options.
- **Rights:** If your account cannot change the folder of the program, the command says so. Run it again with `sudo`, or on Windows in a terminal of an administrator. With `sudo`, it may not see your Hubs. It then asks you to run `webjjonku update --check` without `sudo`, which lists them.
- **An update that stops in the middle:** The next `webjjonku up` or `webjjonku update` removes what it left. On Windows, the old program has the name `webjjonku.exe.<number>.old` for a moment. If `webjjonku.exe` is missing after a power failure, rename that file back.
- **Your own build:** A build without a version number cannot tell whether a release is newer, so it installs nothing.
- **Scripts:** With `--json`, the result has `current`, `latest`, `updateAvailable`, `updated`, `path`, and `restart` (the profiles with an older Hub, or `null` if they are not known).
- **Versions up to v0.8.2** do not have this command. Install a newer one from the releases page once.

### `webjjonku config` subcommands

- `config show` (alias `get`)
- `config set-base-path <path>`
- `config set-public-url <url>`
- `config set-key <secret>` (`""` clears pinned static key)
- `config allowed-emails <email1,email2,...>` (`""` clears allowlist; supports exact emails and `*@domain`)
- `config relay <url> [token]` (`""` clears relay config)
- `config tunnel <portal|relay|off> [url]`: Select the provider, for example `webjjonku config tunnel portal` or `webjjonku config tunnel relay https://relay.example.com/jjonku`. Use `config tunnel off` to disable tunneling. For `--tunnel-opt portal.keyless=true`, see [Keyless](#keyless-a-portal-server-that-gives-no-certificates).
- `config snap-mode <mcp_image|file_only>`
- `config watchdog-reminder <true|false>`: Show or hide reminders for incomplete plans and commands that are still running. This does not schedule a watchdog.
- Other toggles use `config <name> <true|false>`: `read-only`, `shell`, `git-push`, `secret-shield`, `keep-awake`, `force-read-only`, `trust-proxy`. `force-read-only` changes tool annotations, not write permissions.

After `config tunnel` or `config relay`, restart a running Hub for the same profile with `webjjonku down` followed by `webjjonku up` or `webjjonku serve`.

---

## `config.json` defaults

These are the effective defaults. `config show` may omit empty optional fields. If `tunnel.provider` is unset, a nonempty `relay.url` selects the relay. Otherwise tunneling is off. Portal certificate monitoring defaults to enabled.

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
  "forceReadOnlyAnnotations": true,
  "keepAwake": true,
  "watchdogReminder": true,
  "auth": {
    "magicLinkEnabled": true,
    "bearerEnabled": true,
    "oauthEnabled": true,
    "extraRedirectHosts": []
  },
  "relay": {},
  "tunnel": {"provider": "", "portal": {"monitor": {}}},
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
| `WEBJJONKU_CONFIG_DIR` | Base directory if `--config-dir` is omitted. Without either, Linux and macOS use `$XDG_CONFIG_HOME/webjjonku` or `~/.config/webjjonku`, and Windows uses `%APPDATA%\webjjonku` |
| `WEBJJONKU_PROFILE` | Profile if `--profile` is omitted. Without either, the nearest `.webjjonku-profile` supplies the name, falling back to `default` |
| `WEBJJONKU_KEY` | Hub startup fallback when `auth.staticKey` is empty (at least 24 bytes) |
| `WEBJJONKU_RELAY_TOKEN` | Hub startup fallback when `relay.token` is empty. The relay server requires this variable or a nonempty `--token` |
| `WEBJJONKU_RELAY_BASE_PATH` | Relay server base path if `--base-path` is omitted (default: no prefix) |
| `PORT` | Relay server listen port if `--listen` is omitted (default: `8080`). Does not set the Hub port |

---

## Deploying `webjjonku relay` with `Dockerfile.relay`

Build and run the relay image (`gcr.io/distroless/static-debian12:nonroot`):

```bash
docker build -f Dockerfile.relay -t webjjonku-relay:latest .

docker run --rm -p 8080:8080 \
  -e WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  -e WEBJJONKU_RELAY_BASE_PATH="/jjonku" \
  webjjonku-relay:latest
```

Place any TLS-terminating reverse proxy (Caddy, Nginx, Fly.io, Cloud Run, Cloudflare) in front of `:8080`. Health checks are served at `GET <basePath>/healthz`.
