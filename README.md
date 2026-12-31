# wirepaste

**Paste images into Claude Code and Codex over SSH.** Copy on your computer, press the paste key on the server.

![An address is typed into a small window, then a screenshot is pasted into a Claude Code session that was already open over SSH](docs/demo.gif)

<sub>One take, recorded on Linux with the real Claude Code. The "server" is an SSH server on the same machine.</sub>

Over SSH, neither of them can see your clipboard. Claude Code answers `no image over SSH · copy the file over, paste its path`,
Codex `Failed to paste image`. wirepaste is a small desktop app that takes this step away. You type the server address once, in a
window. After that you just paste.

- **From Windows, macOS and Linux.** Claude Code and Codex get the image itself, not a file path.
- **In the Claude Code session you already have open**, tmux included. Codex has to be started again once.
- **Links and files open on your computer too**, if you turn that on: Alt+click them in tmux, in any program, or Ctrl+click them in
  Claude Code.
- **Nothing to configure.** No port forwarding, no edits to your ssh config, nothing to install on the server by hand.

## Install

Get the file for your computer from the [latest release](https://github.com/SeongwoongCho/wirepaste/releases/latest) and open it.

| Your computer | File | |
|---|---|---|
| Windows 10, 11 (x64) | `wirepaste.exe` | Not signed yet: choose **More info**, then **Run anyway** |
| Linux desktop | `wirepaste-linux-….tar.gz` | Unpack it and run `./wirepaste`. Needs `xclip` (X11) or `wl-clipboard` (Wayland) |
| macOS 13+ | `wirepaste-mac.zip` | **Preview.** Not signed yet: **System Settings → Privacy & Security → Open Anyway** |

Type what you type after `ssh`, for example `me@gpu-box` or `-p 2222 -i key.pem ubuntu@10.0.0.5`, and press **Connect**.
Then copy a screenshot or an image file, and in Claude Code or Codex press **Ctrl+V** (Windows, Linux) or **Option+V** (macOS,
where Ctrl+V works too). **Settings** in the window has other keys, and the language: English or Korean.

You can close the window. wirepaste starts when you log in and reconnects by itself. Open it again to add a server, test a
connection, update or uninstall. On Windows it also has an icon next to the clock, and you can pin it to the taskbar. The server
has to run Linux on x86-64 or ARM64. Containers on it can be picked in the window.

### Links and files

Over SSH, a link to a file on the server leads nowhere, and Claude Code answers a click with `Couldn't open your browser`. Turn on
**Settings → Links and files**, and both open on your computer:

| Where you work | Do this | On |
|---|---|---|
| In tmux, in any program | **Alt+click**, or Ctrl+click if you choose that | links, and also plain addresses, folders and file names such as `src/main.go:12` |
| In Claude Code without tmux | **Ctrl+click** | links |
| In a shell | `wirepaste-open <address, file or folder>` | |
| In the window of wirepaste | **Files** | your home folder on the server |

Web pages open in your browser. Images, PDFs and text files open as read-only copies, which are deleted after a day; code and
scripts open as text. For a folder, or a file that cannot be opened directly, such as an archive, a window shows the files of the
server. You can look around there, open files, and download what you want to keep. In Windows Terminal, hold Alt and move the mouse
over the text: what a click would open is marked.

**Alt or Ctrl?** With Alt, Ctrl+click stays what it is in your terminal, tmux and Claude Code. With Ctrl, everything still opens once:
wirepaste takes the click in tmux before Claude Code sees it. tmux then no longer swaps panes with Ctrl+click. In Windows Terminal, click
once the text is marked. Without a mark the terminal takes a click on a link for itself: it opens web pages, but refuses files. On macOS
there is no such choice, because Ctrl+click is the right button there.

It works in sessions that are open already. It is off at first, because it also lets the server do these things: see [Security](#security).

## How it compares

Checked against each project's own documentation on 2026-12-24. Something wrong or out of date? Please open an issue.

| | wirepaste | [cc-clip](https://github.com/ShunmeiCho/cc-clip) | [clipaste](https://github.com/hqhq1025/clipaste) |
|---|---|---|---|
| **From Windows, Claude Code gets** | the image | a file path; sending the image itself is experimental | the image |
| **Setup** | type the address in a window | a command per host, which needs a `Host` entry in `~/.ssh/config` | a command per host |
| **Your ssh config** | stays as it is | gets a `RemoteForward` ² | gets a `RemoteForward` |
| **SSH session that is already open** | keeps working ¹ | open a new one ² | open a new one |
| **Codex** | the image, with the paste key ¹ | the image, with the paste key; needs an X server (Xvfb) on the server | run a command on the server, paste the path it prints |
| **Extra packages on the server** | nothing | `curl`, `bash`, `xclip` or `wl-paste` ² | `curl` |
| **Also** | | **text back to your computer, notifications**, opencode, Cursor | **local paste fixes, WSL2** |
| **Repository since** | new | **March 2026** | **April 2026** |

¹ Start Codex again once. If the server has no suitable folder in your `PATH` yet, the same goes for Claude Code, in a new session. The window tells you.<br>
² In the macOS and Linux setup. The Windows default uploads the image over a separate connection and needs none of this.

Use one of them if you want what is in their "Also" row. The Claude desktop app can also
[run sessions over SSH](https://code.claude.com/docs/en/desktop-ssh), and [Remote Control](https://code.claude.com/docs/en/remote-control)
continues a session in a browser. wirepaste is for `claude` and `codex` in your own terminal.

## How it works

```
clipboard ── wirepaste ════ ssh ════ wl-paste ─┬─ Claude Code
  your computer                      the server └─ Codex
```

To read an image, Claude Code on Linux runs a program called `wl-paste`. wirepaste puts its own `wl-paste` into
a folder of your `PATH` there, usually `~/.local/bin`. It asks your computer for the image, through an ssh connection that the app
keeps open. No port is opened on the server.

Codex does not run a program for this. It reads the clipboard of a Wayland desktop, so the same `wl-paste` also plays a desktop that
has a clipboard and nothing else. A line in `~/.codex/.env` (`WAYLAND_DISPLAY`) tells Codex where it is, and an entry in its
`config.toml` empties that variable for the commands Codex runs.

Windows Terminal keeps Ctrl+V for itself and has nothing to paste when there is only an image. So on Windows the app takes the key at
that moment and presses Alt+V in its place, which Claude Code on the server has learned and Codex knows. It does this only while a
terminal is in front, a server is connected and the clipboard holds an image without text. It asks Windows for this one key and has
no keyboard hook.

For links, a line in Claude Code's `settings.json` (`BROWSER`) names a program of wirepaste, `wirepaste-open`. For files, Claude Code
runs `dbus-send` to ask a file manager, so wirepaste puts its own `dbus-send` next to its `wl-paste`; every other call goes on to the
real one. In tmux, wirepaste binds Alt+click or Ctrl+click in the running server, and leaves your `tmux.conf` alone. Folders and files
come over a second ssh connection. It stays open while Links and files is on, so that a click does not wait for a login, and a big
file does not keep a paste waiting. A file over 100 MB that you download gets a connection of its own.

The mark in Windows Terminal comes from the app on your computer. While Alt is down, it asks the terminal where its rows are, and the
server what an Alt+click in that row and column would open. It draws the mark if the terminal shows the same text there. Alt+click goes
through the mark to tmux. If you chose Ctrl+click, the mark takes it, because Windows Terminal would keep a click on a link.

If several computers are connected to one account, each session gets the clipboard of the computer it came from. Where the server
cannot tell them apart, for example behind one router, it asks the one you came to last.

## Security

**While connected, any program that runs as you or as root on the server can read the image in your clipboard, at any time,
not only when you paste.** Connect only to servers you trust.

- Only images are sent, never text. The window counts them, and the log lists every one.
- **If you turn on Links and files, any such program can also open web pages, images, PDFs and text files on your computer.** At most
  ten a minute. The type goes by the content, so a script opens as text and is not run. Only you can save a file for good, with
  **Download** in the window.
- If your ssh logs in without a question, that is all the app needs. Otherwise it makes its own key, kept in its settings folder. You let it in
  with your password or passphrase, which is used once and never stored, or by running one line on the server yourself. That key can log in as you.
- Your ssh agent is not forwarded, even if your ssh config says so.
- The app looks for a new version only when you press **Check for updates**.
- **Uninstall** in the window removes everything from your computer and your servers, except an Alt+V line in Claude Code's
  `keybindings.json` and the servers you approved in `known_hosts`.

More in [SECURITY.md](SECURITY.md).

## Status

| | |
|---|---|
| Linux | Tested end to end with OpenSSH, Claude Code 2.1.358 and Codex 0.180.0 |
| Windows | Tested end to end under Wine with Microsoft's OpenSSH. CI installs it on a real Windows and reads the clipboard there. Used on a desktop PC |
| macOS | CI installs it on a real macOS and reads the clipboard there. **Nobody has used it on a desktop yet** |

Reports are very welcome, above all from Windows and macOS. A test also pastes into the latest Claude Code and Codex every week, so
that a change there is noticed early.

**Limits**

- The clipboard has to hold one image, or one PNG, JPEG or GIF file.
- On Windows, Ctrl+V works in Windows Terminal, the usual console and terminals that pass it on. In others, such as the one in VS
  Code, and in a terminal that runs as administrator, press Alt+V.
- On macOS, Option+V reaches Codex only if your terminal uses Option as the Alt or Meta key. Ctrl+V always does. Codex knows no other
  keys than these two.
- On Windows the app uses the ssh, keys and hosts of Windows itself, not those inside WSL.
- Links and files: tmux needs `set -g mouse on`, and a binding of your own for that click stays. Windows Terminal takes Ctrl+click on a
  link for itself and refuses those to files, so use tmux there. Without tmux, Claude Code has to draw in full screen
  (`/tui fullscreen`). Files over 100 MB can only be downloaded. Addresses such as `localhost:3000` belong to the server and do not open.
  Neither do logins that end at one; Claude Code then shows an address and asks for the code, as it does without wirepaste.
- Claude Code or Codex has to run on the server you connected, not on another one behind it.
- Codex installed later? Connect the server once more in the window.
- If the server has a Wayland desktop of its own, the window asks before it sets up Codex, because Codex would then find only the X
  clipboard when you use it at that desktop.
- With `ssh -X`, Claude Code asks the X clipboard first.
- sway, i3 and similar Linux desktops do not start apps at login. There, add `wirepaste --login` to your config.

## Build

`./build.sh` needs Go 1.24 or newer and nothing else. The Windows and Linux files of a release are reproducible: check out the
tag, run `./build.sh <tag>` with the Go version in `.go-version`, and compare with `SHA256SUMS`.

[MIT](LICENSE). Not affiliated with Anthropic or OpenAI.
