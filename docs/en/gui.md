# The control panel (`webjjonku-gui`)

`webjjonku-gui` shows and changes everything that `webjjonku config`, `up`, `down`, `status`, `doctor`, `failures`, `rotate-link`, and `revoke` control. It runs as a window or as a page in a browser on the same computer. Both show the same pages, in English and Korean. The CLI keeps working beside it, on the same files and the same Hub.

---

## Start it

Get the archive `webjjonku-gui-<version>-<system>-<processor>` from [GitHub Releases](https://github.com/gosuda/webjjonku/releases), or [build the program yourself](#build-it). Releases up to v0.8.2 do not contain it. Put the program in a folder that you can change, so that it can [update itself](#updates). Windows and macOS can warn you at the first start, because the program has no signature that they know.

| You want | Run |
|----------|-----|
| A window | `webjjonku-gui` |
| A page in your browser | `webjjonku-gui --web` |
| Only the link for the page | `webjjonku-gui --web --no-open` |

Options: `--profile` (the first profile to show), `--config-dir`, `--lang en` or `--lang ko`, and with `--web` also `--port`. The profile and the config directory have the same fallbacks as in the CLI.

## Your first project

1. Open **Folders** and choose **Add a folder**. The folder is saved, the Hub starts, and the folder opens.
2. Only for a web app such as ChatGPT: choose **Turn on Portal** on the page **Home**. The page says what becomes reachable before anything changes. The Hub then downloads the official [Portal program](cli-and-relay.md#the-portal-program) from GitHub and connects. The owner of the Portal server must approve your Hub first, also on a public server. If you trust the owner of a server that gives no certificates, you can use [Keyless](cli-and-relay.md#keyless-a-portal-server-that-gives-no-certificates). The server address, the name, and the other **Options for Portal** on the page **Remote access** do not turn Portal on. They have an effect only while Portal is on.
3. Open **Connect an app**, and copy the address into your AI app. The app then opens the approval page, or it asks for the access key from the same page. Without Portal, you can copy the private link in place of the address.

The first saved folder also turns on **Start the Hub when this program opens**, so your folders are ready each time. You can turn this off on the page **Home**.

**Home** shows every profile with its folders, their paths, and their state. The picture at the top shows the Hub as a star. It shines while the Hub runs, and a folder or an app around it shines when it can work with the Hub. Your own web address does not shine, because the Hub does not check where it leads. If it is the address that Portal gives with your saved options, and Portal is off, the pages say that the Hub does not connect it. To find a setting, press `Ctrl+K` (`Cmd+K` on macOS) and type what you want, for example "read only", or a CLI name such as `git-push`.

## What to know

- **Risky changes ask first.** The question says what becomes possible. A switch and most choices are saved at once. For a text that you type, press `Enter` or choose **Save**. If you choose Portal under **Who can reach this computer**, the **Save** below that choice also saves the options for Portal that you typed. The message about a save offers **Undo** where that is possible.
- **Some settings need a restart of the Hub.** The panel lists them and offers **Restart now**. A restart closes the folders for a moment. Folders that another terminal attached with `webjjonku up` stay closed until you attach them again there.
- **Folders stay as you choose.** With **Open at every start** on, a folder is saved in the profile and does not need this program. With it off, the folder closes when this program ends. Before the window closes, it tells you which folders close and which Hubs keep running. If another terminal or window also opened a folder, apps can use it until that one closes it, even after you take it off the list.
- **A saved folder that you delete, move, or rename stops the next start of the Hub**, also for the other folders of the profile. The panel and `webjjonku up` name the folder. Take it off the list on the page **Folders**, or put it back. An entry without a full path, such as `.`, stops the start from the panel too. `webjjonku serve --root .` leaves one in the profile if you change a setting with `webjjonku config` while it runs. Take it off the list, and add the folder on the page **Folders**.
- **A Hub that a terminal started keeps running** after you save a folder in it with this program. Stop it on the page **Home** or with `webjjonku down`. Only a Hub of `webjjonku up --foreground` or `webjjonku serve` stops with its own terminal. The saved folder then opens at the next start.
- **The relay server** (`webjjonku relay`) and `webjjonku license` are only in the CLI.

## Updates

When the panel opens, it asks GitHub once for the newest version of WebJjonku. If there is a newer one, the page **Home** offers **Update now**. The page **Health** shows the version too. There you can also look again, or read what is new. The panel installs nothing without your click.

- **Checks before the change:** The panel compares the download with the SHA-256 checksum of the release, and starts the new program once. If one of them fails, the old program stays.
- **After the update:** Close the program and open it again to use the new version. For the page in a browser, stop `webjjonku-gui` in its terminal and start it again.
- **The Hub** keeps its version until it restarts. The page **Home** says so and offers **Restart now**.
- **macOS:** The program cannot replace itself. The panel opens the download page, and you replace the app.
- **The CLI** is a separate program. Update it with [`webjjonku update`](cli-and-relay.md#updates).
- **Your own build** looks by itself only if it knows its version, for example from `WEBJJONKU_VERSION`.

## The page in a browser

The server listens on `127.0.0.1` only, and there is no option for another address. It prints a link that works once and then prints a new one. A session ends after 12 hours without use, or when the program ends. The page refuses requests from another address, another website, or a proxy. Press `Ctrl+C` in the terminal to stop.

The page draws with WebGL 2. The panel has its own fonts (IBM Plex) with all Korean letters. For the letters of other languages, for example in the name of a folder, the page uses one font of your computer. A letter that is in none of them shows as a box.

The panel has one dark look. It does not follow the light or dark mode of your system.

The desktop window supports screen readers on macOS and Windows. The page in a browser and the window on Linux do not.

## Build it

Use the Go version in [go.mod](../../go.mod). In the repository directory:

```bash
sh scripts/build-gui.sh          # for this computer
sh scripts/build-gui.sh windows  # or macos, or linux
```

The result is in `gui/build`, together with its license notices. If you pass the program on, include these files.

| System | Program in `gui/build` |
|--------|------------------------|
| Windows | `webjjonku-gui.exe` |
| macOS | `webjjonku-gui.app`. For a start with options: `webjjonku-gui.app/Contents/MacOS/webjjonku-gui` |
| Linux | `webjjonku-gui-linux-amd64/usr/bin/webjjonku-gui`, or `arm64` in place of `amd64` |

The control panel is a separate Go module in [gui](../../gui), so the CLI and the relay image do not contain it.

On Windows before Windows 11 24H2, a console window shows for a moment when the program starts from an icon.

## The scoreboard

[gui-scoreboard.md](../gui-scoreboard.md) rates the panel with 100 points: coverage of all settings, how easy they are to find, clear words, safe changes, and use with a keyboard. Tests on the real panel measure 85 points. Only a person can give the other 15. If you add a setting to the CLI, the tests fail until the panel has it too:

```bash
cd gui
go test ./internal/scoreboard -update
```
