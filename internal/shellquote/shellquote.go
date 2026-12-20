// Package shellquote quotes values for safe interpolation into POSIX
// shell scripts.
package shellquote

import "strings"

// Quote wraps s in POSIX single quotes. No shell metacharacter is
// active inside single quotes, so the result is safe anywhere a shell
// word is expected; an embedded single quote is written as close
// quote, escaped quote, reopen quote.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
