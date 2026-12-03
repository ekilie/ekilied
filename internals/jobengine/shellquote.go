package jobengine

import "strings"

// shellQuote wraps a command so supervisor passes it to /bin/bash -lc as a
// single argument. Supervisor splits command= with POSIX shell rules, so
// wrapping in single quotes preserves pipes, &&, variables and loops. Embedded
// single quotes use the '\” idiom, which shlex reads back as one literal quote.
func shellQuote(command string) string {
	return "'" + strings.ReplaceAll(command, "'", `'\''`) + "'"
}
