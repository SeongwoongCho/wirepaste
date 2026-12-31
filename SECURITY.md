# Security

## Reporting a problem

Please use [private vulnerability reporting](https://github.com/SeongwoongCho/wirepaste/security/advisories/new), not a public issue.

## What to know before you connect a server

**The server can ask at any time.** The app answers every request from the server for the current clipboard image. It cannot know
whether you pressed a key. Anything that runs as your user on the server, or as root, can make such a request, and that includes
a coding agent. Text is never sent. An image can go as it is, with whatever its file
holds besides the picture, such as the place a photo was taken.

**Links and files, if you turn them on.** The server can then also ask the app to open something, again without a click. The app decides
what that may be: an `http` or `https` address, or a copy of a file. Images, PDFs and text are opened. For anything
else, a window shows the files of the server, and nothing is saved until you press **Download** there. Such a file keeps its name, as one
from a browser does, and is marked as a download on Windows and macOS. A web page can do whatever web pages
can do in your browser, and an address can carry data from the server. The file goes to the program that your system uses for its type,
so a flaw in that program can be reached from the server.

**Several people, one account.** Everybody who uses the account can read the clipboard image of every computer that is connected to it,
and can open links and files on those that have this turned on.

**The app's own key.** If ssh cannot log in without a question, the app makes a key for itself, in its settings folder. You put it
into `~/.ssh/authorized_keys` on the server, either by typing your password or passphrase once, or by running one line there yourself.
The key has the `restrict` option but no passphrase, because the app has to connect without you, and it can run commands as you.

## What it changes

| Where | What |
|---|---|
| Your computer | The app and its settings in your user folder, a start-at-login entry while at least one server is set up, a menu entry, and the servers you approve in `~/.ssh/known_hosts` |
| The server | One file, `wl-paste`, in `~/.local/bin` or next to `claude` in your home folder, and sockets in `~/.cache/wirepaste`. The line with the app's key in `authorized_keys`, if it was needed. Another tool's `wl-paste` is renamed only if you agree |
| For root, or in a container | `/usr/local/bin/wl-paste` instead, if no folder below the home folder is in `PATH`. Only root can run it |
| Claude Code | From Windows and macOS: one Alt+V line in `keybindings.json`, and from macOS one for `√`, which Option+V types in many terminals. If you choose another key on macOS or Linux, a line for that one |
| With Links and files turned on | On the server: two links to `wl-paste` in the same folder, `wirepaste-open` and `dbus-send`, and `BROWSER` in the `env` of Claude Code's `settings.json`. If you have another `BROWSER` there, it stays. In your running tmux servers, a binding for Alt+click, if there is none, or for Ctrl+click, if you chose that and it only swaps panes as usual; `tmux.conf` is not changed. On your computer: copies of opened files in the app's folder, for a day |
| Codex, if it is there | In its settings folder, usually `~/.codex`: `WAYLAND_DISPLAY` in `.env`, and in `config.toml` an entry that empties it for the commands Codex runs. In a container also an empty `SSH_TTY` in `.env`, so that Codex copies text through the terminal. All of these lines end with `# wirepaste`. If a file is written in a way that is not safe to change, it is left alone and the window says so |

**Uninstall** takes all of it back, except the lines for Alt+V and `√`, and `known_hosts`. If a server cannot be reached, the window lists what to
delete there by hand.

## How it protects you

- The window is a page on `127.0.0.1` with a random port. It opens with a code that works once and for one minute. Every call needs a
  secret token and the exact host name, so other web pages and other users of your computer cannot use it.
- Unknown host keys are shown before anything is sent to the server, and exactly the key you approved is saved. If your ssh config
  turns this check off for a host, it is off here too.
- Links and files are off until you turn them on, and turning them off works at once. Addresses with a user name in them, of the
  computer itself (`localhost`, `127.0.0.1`) and with unusual host names are refused. The name of a copied file is made to fit its
  content, so that nothing arrives as a program or a script. What tmux hands over from the screen is quoted, and never run. At most ten things open in a minute. The log lists each one, for addresses only the host.
- A password only goes to the server it was typed for. If there is a jump host on the way, the window does not ask for one at all.
- If Docker on the server refuses your account, the app tries `sudo -n docker` once, which never asks for a password but can show up in
  the log of the server's administrator.
- The hidden connection turns off agent, X11 and port forwarding, and `LocalCommand`, whatever your ssh config says.
- Refused logins are repeated only after minutes, so that the app does not hammer the server.
- There is no telemetry. The app talks to your ssh servers, and to GitHub only when you press **Check for updates** or **Update now**.
  An update comes from the releases of this repository over https, and is started only if it has the SHA-256 that GitHub states for it.
- On Windows the app takes over the paste key while a terminal is in front, a server is connected and an image is in the clipboard. It
  registers this one key with `RegisterHotKey`. There is no keyboard hook, so it cannot see what you type.
- With Links and files turned on, the app also looks whether Alt, Ctrl or Shift is down while a Windows Terminal is in front. While you
  hold Alt, or Ctrl if you chose Ctrl+click, it sends the row and the column under the mouse to the servers you are connected to, and marks what they say a click would
  open. To find out whether the terminal shows that server at all, it reads the text in the place of the mark. That text stays on your
  computer. With Ctrl+click, a click on the mark goes to the app and opens what was marked, by the same rules as everything else. The app
  sees no other clicks.

Tests for most of these points are in [`unit_test.go`](unit_test.go) and [`e2e_test.go`](e2e_test.go).
