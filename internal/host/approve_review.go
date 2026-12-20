package host

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"
)

// reviewFile is something `devm approve` shows: a config file, or the
// folder's origin URL as a one-line file, as approved and as it is now.
// nil is one that does not exist; empty, not nil, is an empty file.
type reviewFile struct {
	title             string
	approved, current []byte
}

// approveReview is the review of files: a section for each one that
// exists on either side, in order, and the summary of their warnings.
func approveReview(files []reviewFile) ([]*hostv1.DiffSection, []string) {
	var sections []*hostv1.DiffSection
	titles := make([]string, len(files))
	flagged, spaced := map[string][]int{}, map[string][]int{}
	for i, f := range files {
		titles[i] = f.title
		if f.approved == nil && f.current == nil {
			continue
		}
		lines := lineDiff(f.approved, f.current)
		var warnings []string
		if n := nonASCIILines(f.current); len(n) > 0 {
			flagged[f.title] = n
			warnings = append(warnings, escapeWarning(f.title, n))
		}
		if n := whitespaceLines(lines); len(n) > 0 {
			spaced[f.title] = n
			warnings = append(warnings, whitespaceWarning(f.title, n))
		}
		sections = append(sections, &hostv1.DiffSection{Title: f.title, Lines: diffSectionLines(f.approved, f.current, lines), Warnings: warnings})
	}
	return sections, reviewSummary(titles, flagged, spaced)
}

// diffSectionLines is a file's diff as the review shows it. Each
// line's text is ready to print: every character the terminal could
// act on or hide is already marked in reverse video (markLine).
func diffSectionLines(old, new []byte, lines []diffLine) []*hostv1.DiffLine {
	var out []*hostv1.DiffLine
	if old != nil && len(old) == 0 {
		out = append(out, &hostv1.DiffLine{Kind: wire.DiffNote, Text: "(approved: empty file)"})
	}
	if new != nil && len(new) == 0 {
		out = append(out, &hostv1.DiffLine{Kind: wire.DiffNote, Text: "(current: empty file)"})
	}
	for _, l := range lines {
		kind := wire.DiffAdd
		switch l.op {
		case ' ':
			kind = wire.DiffCtx
		case '-':
			kind = wire.DiffDel
		}
		out = append(out, &hostv1.DiffLine{Kind: kind, Text: markLine(l.text)})
		if l.noEOL {
			out = append(out, &hostv1.DiffLine{Kind: wire.DiffNote, Text: `\ No newline at end of file`})
		}
	}
	return out
}

// diffLine is one line of a file's diff: op is ' ' for a line in both
// files, '-' for one only the approved file has, '+' for one only the
// current file has; n is its 1-based number in the current file (0 for
// a '-' line); noEOL marks a file's last line when the file does not
// end in a newline.
type diffLine struct {
	op    byte
	text  string
	n     int
	noEOL bool
}

// fileLine is a line of a file, as lineDiff compares them: a last line
// without a final newline differs from the same text with one.
type fileLine struct {
	text  string
	noEOL bool
}

// fileLines splits b into lines, marking a last line with no final
// newline.
func fileLines(b []byte) []fileLine {
	var out []fileLine
	for _, l := range splitLines(b) {
		out = append(out, fileLine{text: l})
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		out[len(out)-1].noEOL = true
	}
	return out
}

// lineDiff compares the approved and current file line by line. It
// shows every current line, as context or added, which is what the
// review needs; a line inserted near the top shows every later approved
// line as removed and added again.
func lineDiff(old, new []byte) []diffLine {
	oldLines := fileLines(old)
	newLines := fileLines(new)
	var out []diffLine
	i, j := 0, 0
	for i < len(oldLines) || j < len(newLines) {
		switch {
		case i < len(oldLines) && j < len(newLines) && oldLines[i] == newLines[j]:
			out = append(out, diffLine{' ', newLines[j].text, j + 1, newLines[j].noEOL})
			i++
			j++
		case i < len(oldLines) && (j >= len(newLines) || oldLines[i] != newLines[j]):
			out = append(out, diffLine{'-', oldLines[i].text, 0, oldLines[i].noEOL})
			i++
		default:
			out = append(out, diffLine{'+', newLines[j].text, j + 1, newLines[j].noEOL})
			j++
		}
	}
	return out
}

// markLine is a line of a config file as the review shows it: every
// character but printable ASCII is written as <U+XXXX> (\xNN for a
// byte that is not UTF-8), each tab as \t and each space that ends the
// line as <SP>, all in reverse video, so the user sees every byte they
// approve and can tell an escape from text that reads the same.
func markLine(line string) string {
	return termsafe.MarkLine(line, func(esc string) string { return "\x1b[7m" + esc + "\x1b[27m" })
}

// whitespaceLines are the current-file line numbers of the added or
// changed lines that hold a tab or end in whitespace.
func whitespaceLines(lines []diffLine) []int {
	var out []int
	for _, l := range lines {
		if l.op == '+' && termsafe.HiddenWhitespace(l.text) {
			out = append(out, l.n)
		}
	}
	return out
}

// nonASCIILines are the 1-based numbers of content's lines that hold a
// character outside printable ASCII and tab.
func nonASCIILines(content []byte) []int {
	var lines []int
	for n, line := range splitLines(content) {
		if termsafe.NonASCII(line) {
			lines = append(lines, n+1)
		}
	}
	return lines
}

// escapeWarning warns, above the diff, about the lines of the file
// being approved that hold a character outside printable ASCII: a line
// that could read differently in an editor or a terminal than it does
// in the diff.
func escapeWarning(title string, lines []int) string {
	noun, verb := "line", "holds"
	if len(lines) > 1 {
		noun, verb = "lines", "hold"
	}
	return fmt.Sprintf("%s %s %s %s characters outside printable ASCII "+
		"(such as a carriage return, an escape sequence, a bidi override, or an invisible or look-alike character). "+
		"The diff shows each one as <U+XXXX> in reverse video; read those lines before approving.",
		title, noun, joinInts(lines), verb)
}

// whitespaceWarning warns, above the diff, about the added or changed
// lines of the file being approved that hold a tab or end in
// whitespace: bash reads both, and the terminal shows neither.
func whitespaceWarning(title string, lines []int) string {
	noun, verb := "line", "adds"
	if len(lines) > 1 {
		noun, verb = "lines", "add"
	}
	return fmt.Sprintf("%s %s %s %s a tab or trailing whitespace, "+
		"which can change what a script does (where a heredoc ends, for one). "+
		"The diff shows each tab as \\t and each trailing space as <SP> in reverse video; read those lines before approving.",
		title, noun, joinInts(lines), verb)
}

// reviewSummary repeats the warnings, one line each, for right before
// the prompt, so a long diff cannot have scrolled them out of sight.
func reviewSummary(titles []string, flagged, spaced map[string][]int) []string {
	var out []string
	if total, parts := countFlagged(titles, flagged); total > 0 {
		noun := "line holds"
		if total > 1 {
			noun = "lines hold"
		}
		out = append(out, fmt.Sprintf("%d %s characters outside printable ASCII (%s), shown above as <U+XXXX>.", total, noun, parts))
	}
	if total, parts := countFlagged(titles, spaced); total > 0 {
		noun := "added line holds"
		if total > 1 {
			noun = "added lines hold"
		}
		out = append(out, fmt.Sprintf("%d %s a tab or trailing whitespace (%s), shown above as \\t and <SP>.", total, noun, parts))
	}
	return out
}

// countFlagged is how many lines flagged holds, and the files and line
// numbers as the summary lists them, in the order of titles.
func countFlagged(titles []string, flagged map[string][]int) (int, string) {
	total := 0
	var parts []string
	for _, title := range titles {
		if lines := flagged[title]; len(lines) > 0 {
			total += len(lines)
			parts = append(parts, title+": "+joinInts(lines))
		}
	}
	return total, strings.Join(parts, "; ")
}

func joinInts(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return strings.Split(s, "\n")
}

// originLine is an approval origin as a one-line file for the review;
// nil when there is none.
func originLine(origin *string) []byte {
	if origin == nil {
		return nil
	}
	return []byte(*origin + "\n")
}
