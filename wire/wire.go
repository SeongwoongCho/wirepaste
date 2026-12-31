// Package wire holds what the desktop app and the program on the server agree on.
package wire

import "bytes"

const (
	// Flag tells the wl-paste on the server that the app is calling, not Claude Code.
	Flag = "--wirepaste"

	// Mark starts each line that the app has to find between the greetings of a login shell.
	Mark = "@@wirepaste "

	// AgentVersion goes up with every change to the agent, and the app then replaces older ones on the
	// servers. A newer agent has to keep working with older apps: several computers can share an account.
	AgentVersion = 5

	MaxOpen = 100 << 20 // bigger files do not open directly
	Start   = 8000      // so much of a file tells its kind
)

// Kind returns the endings that fit the start of a file, or nil if it does not open directly. Only a few kinds open as
// what they are. Anything else without a zero byte is shown as text.
func Kind(start []byte) (ends []string) {
	is := func(s string) bool { return bytes.HasPrefix(start, []byte(s)) }
	switch {
	case is("\x89PNG\r\n\x1a\n"):
		return []string{".png"}
	case is("\xff\xd8\xff"):
		return []string{".jpg", ".jpeg"}
	case is("GIF87a"), is("GIF89a"):
		return []string{".gif"}
	case is("RIFF") && len(start) >= 14 && string(start[8:14]) == "WEBPVP":
		return []string{".webp"}
	case is("%PDF-"):
		return []string{".pdf"}
	case bytes.IndexByte(start, 0) < 0:
		return []string{".txt"}
	}
	return nil
}
