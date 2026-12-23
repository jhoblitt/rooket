package vm

import (
	"regexp"
	"strings"
	"unicode"
)

// terminalControl matches an ANSI control sequence or operating system command,
// of which a guest's console holds many.
var terminalControl = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b\n]*(?:\x07|\x1b\\)?`)

// Printable is s without terminal control sequences or control characters
// other than newline and tab. What a guest prints is the guest's to
// choose, and is shown on the user's terminal.
func Printable(s string) string {
	s = terminalControl.ReplaceAllString(strings.ToValidUTF8(s, "\uFFFD"), "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, s)
}
