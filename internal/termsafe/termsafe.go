// Package termsafe neutralises text from the guest before devm shows it
// in the user's terminal. The guest writes its stderr, its error
// messages, its process names and the config files the user approves,
// and a terminal acts on what it prints: an escape sequence can recolor
// or clear the screen, retitle the window, or erase a line; a carriage
// return lets later text overwrite earlier text; a bidi override
// reorders a line; a zero-width character is invisible. Each such
// character is shown as an escape instead: \r, \x1b, <U+202E>, and \xff
// for a byte that is not UTF-8. Newlines and tabs pass through.
//
// ASCII is stricter, an allowlist, for guest-written file content shown
// for the user to approve or act on (the approve diff, the propose
// refusal, snapshot metadata): every character but printable ASCII,
// newline and tab is shown as <U+XXXX>, so no invisible, reordering or
// look-alike character can hide text, whatever Unicode category it is
// in. MarkLine adds the whitespace a terminal hides but bash reads, for
// a line of a file the user approves: each tab is shown as \t, and each
// space that ends the line as <SP>. A heredoc's end marker with a
// trailing space, or one indented with a tab under <<-, changes where
// the heredoc ends.
//
// String is for text shown as itself (errors, names).
// Stream is for the output of a program the guest runs for devm
// (provisioning), where a carriage return redraws a progress line:
// there it becomes a line break, and everything else is escaped as in
// String.
package termsafe

import (
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// String returns s with every character a terminal would act on or
// hide, other than newline and tab, written as a visible escape.
func String(s string) string {
	return Mark(s, func(esc string) string { return esc })
}

// Mark is String with each escape passed through mark, so a caller can
// set an escape apart from literal text that reads the same (a file
// that holds the four characters `\x1b` next to one holding ESC).
func Mark(s string, mark func(esc string) string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if esc, ok := escape(s[i:i+size], r, size); ok {
			b.WriteString(mark(esc))
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// Stream returns s as String does, except that a carriage return, alone
// or before a newline, becomes a newline: a progress line a program
// redraws in place shows as successive lines.
func Stream(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return String(strings.ReplaceAll(s, "\r", "\n"))
}

// Escapes reports whether String would change s.
func Escapes(s string) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if _, ok := escape(s[i:i+size], r, size); ok {
			return true
		}
		i += size
	}
	return false
}

// escape is the escape for character r, encoded in s (size bytes), and
// whether it needs one.
func escape(s string, r rune, size int) (string, bool) {
	switch {
	case r == utf8.RuneError && size == 1:
		return fmt.Sprintf(`\x%02x`, s[0]), true
	case r == '\n' || r == '\t':
		return "", false
	case r == '\r':
		return `\r`, true
	case r == '\b':
		return `\b`, true
	case r < 0x80 && unicode.IsControl(r):
		return fmt.Sprintf(`\x%02x`, r), true
	case unicode.IsControl(r), // C1 controls: 0x9b is a CSI on its own
		unicode.Is(unicode.Cf, r), // bidi overrides and isolates, zero-width characters, BOM
		unicode.Is(unicode.Zl, r),
		unicode.Is(unicode.Zp, r):
		return fmt.Sprintf("<U+%04X>", r), true
	}
	return "", false
}

// ASCII returns s with every character but printable ASCII (0x20-0x7E),
// newline and tab written as <U+XXXX>, and every byte that is not UTF-8
// as \xNN.
func ASCII(s string) string {
	return MarkASCII(s, func(esc string) string { return esc })
}

// MarkASCII is ASCII with each escape passed through mark.
func MarkASCII(s string, mark func(esc string) string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if esc, ok := escapeASCII(s[i], r, size); ok {
			b.WriteString(mark(esc))
		} else {
			b.WriteByte(s[i])
		}
		i += size
	}
	return b.String()
}

// NonASCII reports whether ASCII would change s.
func NonASCII(s string) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if _, ok := escapeASCII(s[i], r, size); ok {
			return true
		}
		i += size
	}
	return false
}

// escapeASCII is ASCII's escape for character r, whose first byte is
// first and whose encoding is size bytes long, and whether it needs one.
func escapeASCII(first byte, r rune, size int) (string, bool) {
	switch {
	case r == utf8.RuneError && size == 1:
		return fmt.Sprintf(`\x%02x`, first), true
	case r == '\n' || r == '\t' || (r >= 0x20 && r <= 0x7e):
		return "", false
	}
	return fmt.Sprintf("<U+%04X>", r), true
}

// MarkLine is MarkASCII for one line of a file shown for approval, with
// each tab written as \t and each space in the run of spaces and tabs
// that ends the line written as <SP>, both passed through mark.
func MarkLine(line string, mark func(esc string) string) string {
	tail := len(strings.TrimRight(line, " \t"))
	var b strings.Builder
	start := 0
	for i := 0; i < len(line); i++ {
		var esc string
		switch {
		case line[i] == '\t':
			esc = `\t`
		case line[i] == ' ' && i >= tail:
			esc = "<SP>"
		default:
			continue
		}
		// A space or tab byte is never part of a longer UTF-8 sequence,
		// so cutting here keeps every character whole.
		b.WriteString(MarkASCII(line[start:i], mark))
		b.WriteString(mark(esc))
		start = i + 1
	}
	b.WriteString(MarkASCII(line[start:], mark))
	return b.String()
}

// HiddenWhitespace reports whether line holds whitespace MarkLine marks:
// a tab, or a space at its end.
func HiddenWhitespace(line string) bool {
	return strings.Contains(line, "\t") || strings.HasSuffix(line, " ")
}

// ASCIIWriter is w with everything written through ASCII, holding a
// character split across two writes until its last byte arrives.
func ASCIIWriter(w io.Writer) io.Writer {
	return &writer{w: w, conv: ASCII}
}

// Writer is w with everything written through String. A character
// split across two writes is held until its last byte arrives, so it is
// not shown as invalid bytes.
func Writer(w io.Writer) io.Writer {
	return &writer{w: w, conv: String}
}

// writer holds back only the trailing bytes of a character a write ends
// inside, for the next write to complete. Every caller writes whole
// lines, each ending in a newline, and a newline ends any character
// before it, so nothing is held once a caller's output ends; a stream
// that ended inside a character with no line after it would lose those
// bytes, which no caller produces.
type writer struct {
	w       io.Writer
	conv    func(string) string
	pending []byte
}

func (w *writer) Write(p []byte) (int, error) {
	buf := append(w.pending, p...)
	cut := len(buf)
	// Hold back a trailing character that is still incomplete.
	for back := 1; back <= utf8.UTFMax-1 && back <= len(buf); back++ {
		if utf8.RuneStart(buf[len(buf)-back]) {
			if !utf8.FullRune(buf[len(buf)-back:]) {
				cut = len(buf) - back
			}
			break
		}
	}
	w.pending = append([]byte(nil), buf[cut:]...)
	if _, err := io.WriteString(w.w, w.conv(string(buf[:cut]))); err != nil {
		return 0, err
	}
	return len(p), nil
}
