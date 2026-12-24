# Security

## Reporting a problem

Please use [private vulnerability reporting](https://github.com/SeongwoongCho/wirepaste/security/advisories/new), not a public issue.

## What to know before you connect a server

**The server can ask at any time.** The app answers every request from the server for the current clipboard image. It cannot know
whether you pressed a key. Anything that runs as your user on the server, or as root, can make such a request, and that includes
a coding agent. Only images are sent. Text and files that are not images never leave your computer.

**Several people, one account.** Everybody who uses the account can read the clipboard image of every computer that is connected to it.

**The app's own key.** If ssh cannot log in without a question, the app makes a key for itself, `~/.ssh/wirepaste_ed25519`. You put it
into `~/.ssh/authorized_keys` on the server, either by typing your password or passphrase once, or by running one line there yourself.
The key has the `restrict` option but no passphrase, because the app has to connect without you, and it can run commands as you.

## What it changes

| Where | What |
|---|---|
| Your computer | The app and its settings in your user folder, a start-at-login entry while at least one server is set up, a menu entry, the key above if it was needed, and the servers you approve in `~/.ssh/known_hosts` |
| The server | One file, `wl-paste`, in `~/.local/bin` or next to `claude` in your home folder, and sockets in `~/.cache/wirepaste` |
| For root, or in a container | `/usr/local/bin/wl-paste` instead, if no folder below the home folder is in `PATH`. Only root can run it |
| Claude Code | From Windows only: one Alt+V line in `keybindings.json` |

**Uninstall** takes all of it back, except the Alt+V line and `known_hosts`. If a server cannot be reached, the window lists what to
delete there by hand.

## How it protects you

- The window is a page on `127.0.0.1` with a random port. It opens with a code that works once and for one minute. Every call needs a
  secret token and the exact host name, so other web pages and other users of your computer cannot use it.
- Unknown host keys are shown before anything is sent to the server, and exactly the key you approved is saved.
- A password only goes to the server it was typed for. If there is a jump host on the way, the window does not ask for one at all.
- The hidden connection turns off agent, X11 and port forwarding, and `LocalCommand`, whatever your ssh config says.
- Refused logins are repeated only after minutes, so your address does not get banned.
- There is no telemetry and no update check. The app talks to your ssh servers and to nothing else.

Tests for these points are in [`unit_test.go`](unit_test.go) and [`e2e_test.go`](e2e_test.go).
