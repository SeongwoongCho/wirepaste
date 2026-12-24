// Package wire holds what the desktop app and the program on the server agree on.
package wire

const (
	// Flag tells the wl-paste on the server that the app is calling, not Claude Code.
	Flag = "--wirepaste"

	// Mark starts each line that the app has to find between the greetings of a login shell.
	Mark = "@@wirepaste "

	// AgentVersion goes up with every change to the agent, and the app then replaces older ones on the
	// servers. A newer agent has to keep working with older apps: several computers can share an account.
	AgentVersion = 1
)
