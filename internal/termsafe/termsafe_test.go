package termsafe

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Control and escape characters are shown, not acted on: an escape
// sequence the guest wrote cannot recolor, move, retitle or clear the
// user's terminal. Newlines and tabs, and ordinary text in any script,
// pass through.
func TestString(t *testing.T) {
	for in, want := range map[string]string{
		"plain text":                          "plain text",
		"line one\nline two\tend":             "line one\nline two\tend",
		"red \x1b[31mtext\x1b[0m":             `red \x1b[31mtext\x1b[0m`,
		"title \x1b]0;pwned\x07":              `title \x1b]0;pwned\x07`,
		"cr\roverwrite":                       `cr\roverwrite`,
		"back\bspace del\x7f":                 `back\bspace del\x7f`,
		"c1 \u009b31m csi":                    `c1 <U+009B>31m csi`,
		"unicode ok: h\u00e9llo \u65e5\u672c": "unicode ok: h\u00e9llo \u65e5\u672c",
		"invalid \xff byte":                   `invalid \xff byte`,
	} {
		assert.Equal(t, want, String(in), "%q", in)
	}
}

// Characters that reorder a line or are invisible are shown too: a bidi
// override can make a line read differently from what it holds, and a
// zero-width character hides in plain sight.
func TestString_BidiAndInvisible(t *testing.T) {
	for _, r := range []rune{
		0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // embeddings and overrides
		0x2066, 0x2067, 0x2068, 0x2069, // isolates
		0x200B, 0x200C, 0x200D, 0x200E, 0x200F, // zero-width and marks
		0xFEFF,         // BOM, zero-width no-break space
		0x2028, 0x2029, // line and paragraph separators
	} {
		got := String("a" + string(r) + "b")
		assert.Equal(t, "a<U+"+hex4(r)+">b", got, "%U", r)
		assert.True(t, Escapes(string(r)), "%U", r)
	}
	assert.False(t, Escapes("plain\ttext\nh\u00e9llo \u65e5\u672c"))
}

func hex4(r rune) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[r>>12&0xF], digits[r>>8&0xF], digits[r>>4&0xF], digits[r&0xF]})
}

// Mark sets each escape apart, so a reader can tell an escaped ESC from
// a file that holds the text `\x1b`.
func TestMark(t *testing.T) {
	got := Mark(`lit \x1b real `+"\x1b[2K", func(esc string) string { return "[" + esc + "]" })
	assert.Equal(t, `lit \x1b real [\x1b][2K`, got)
}

// Stream turns a carriage return into a line break, so a progress line
// redrawn in place shows as successive lines, and still escapes the rest.
func TestStream(t *testing.T) {
	for in, want := range map[string]string{
		"10%\r50%\r100%":       "10%\n50%\n100%",
		"windows\r\nline":      "windows\nline",
		"esc \x1b[2K\rafter":   `esc \x1b[2K` + "\nafter",
		"bidi \u202e reversed": "bidi <U+202E> reversed",
	} {
		assert.Equal(t, want, Stream(in), "%q", in)
	}
}

func TestWriter(t *testing.T) {
	var b strings.Builder
	_, err := Writer(&b).Write([]byte("a\x1b[2Jb\n"))
	assert.NoError(t, err)
	assert.Equal(t, `a\x1b[2Jb`+"\n", b.String())
}

// A character split across writes comes out whole.
func TestWriter_SplitCharacter(t *testing.T) {
	var b strings.Builder
	w := Writer(&b)
	word := []byte("\u65e5\u672c")
	_, _ = w.Write(word[:2])
	_, _ = w.Write(word[2:])
	assert.Equal(t, "\u65e5\u672c", b.String())
}

// A line that ends inside a character still comes out whole: the
// newline ends the character, so its bytes are shown, escaped, with
// the line, never held past it.
func TestWriter_ATruncatedCharacterBeforeANewlineIsShown(t *testing.T) {
	for name, w := range map[string]func(io.Writer) io.Writer{"Writer": Writer, "ASCIIWriter": ASCIIWriter} {
		var b strings.Builder
		_, _ = w(&b).Write([]byte("cut \xe6\x97\n"))
		assert.Equal(t, `cut \xe6\x97`+"\n", b.String(), name)
	}
}

// ASCII is an allowlist: anything but printable ASCII, newline and tab
// is shown as <U+XXXX>, so no invisible or look-alike character outside
// a category list can hide text in what the user approves.
func TestASCII(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n":            "plain\ttext\n",
		"cr\resc\x1b[2K":           "cr<U+000D>esc<U+001B>[2K",
		"deps\U000E0100\U000E0101": "deps<U+E0100><U+E0101>",     // variation selectors
		"a\ufe0fb":                 "a<U+FE0F>b",                 // variation selector
		"x\u3164y\u115f\uffa0":     "x<U+3164>y<U+115F><U+FFA0>", // Hangul fillers
		"\u0378":                   "<U+0378>",                   // unassigned
		"\u034f\u180b\u17b4":       "<U+034F><U+180B><U+17B4>",   // CGJ, Mongolian FVS, Khmer
		"g\u0456thub \u00a0x":      "g<U+0456>thub <U+00A0>x",    // homoglyph, NBSP
		"bad \xff byte":            `bad \xff byte`,
		"\u202e\u200b\ufeff":       "<U+202E><U+200B><U+FEFF>",
		"\x7f":                     "<U+007F>",
	} {
		assert.Equal(t, want, ASCII(in), "%q", in)
		assert.Equal(t, want != in, NonASCII(in), "%q", in)
	}
}

func TestASCIIWriter(t *testing.T) {
	var b strings.Builder
	w := ASCIIWriter(&b)
	word := []byte("\u00e9\x1b")
	_, _ = w.Write(word[:1])
	_, _ = w.Write(word[1:])
	assert.Equal(t, "<U+00E9><U+001B>", b.String())
}

// A line shown for approval also shows the whitespace bash reads but a
// terminal hides: each tab, and each space that ends the line.
func TestMarkLine(t *testing.T) {
	mark := func(esc string) string { return "[" + esc + "]" }
	for in, want := range map[string]string{
		"plain text":       "plain text",
		"EOF ":             "EOF[<SP>]",
		"x  \t ":           "x[<SP>][<SP>][\\t][<SP>]",
		"\tEOF":            "[\\t]EOF",
		"a\tb c":           "a[\\t]b c",
		"   ":              "[<SP>][<SP>][<SP>]",
		"cr\r ":            "cr[<U+000D>][<SP>]",
		"nbsp ":            "nbsp[<U+00A0>]",
		"":                 "",
		"       echo hi":   "       echo hi",
		"literal \\t text": "literal \\t text",
	} {
		assert.Equal(t, want, MarkLine(in, mark), "%q", in)
	}
}

func TestHiddenWhitespace(t *testing.T) {
	for in, want := range map[string]bool{
		"plain text":     false,
		"       indent":  false,
		"EOF ":           true,
		"\tEOF":          true,
		"a\tb":           true,
		"nbsp ":          false, // NonASCII's to flag
		"":               false,
		"trailing tab\t": true,
	} {
		assert.Equal(t, want, HiddenWhitespace(in), "%q", in)
	}
}
