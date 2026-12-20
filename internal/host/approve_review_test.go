package host

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/wire"
)

// sectionView and lineView are a review's section and line as plain
// values, to compare with.
type sectionView struct {
	Title    string
	Lines    []lineView
	Warnings []string
}

type lineView struct{ Kind, Text string }

// reviewView is approveReview of files, its sections as views.
func reviewView(files []reviewFile) ([]sectionView, []string) {
	sections, summary := approveReview(files)
	var out []sectionView
	for _, s := range sections {
		v := sectionView{Title: s.GetTitle(), Warnings: s.GetWarnings()}
		for _, l := range s.GetLines() {
			v.Lines = append(v.Lines, lineView{l.GetKind(), l.GetText()})
		}
		out = append(out, v)
	}
	return out, summary
}

// rv is text in reverse video, as the review marks an escape.
func rv(esc string) string { return "\x1b[7m" + esc + "\x1b[27m" }

// scriptReview is the review of a devm.sh going from approved to
// current, with devm.yaml unchanged; nil is a file that does not exist.
func scriptReview(approved, current *string) ([]sectionView, []string) {
	b := func(s *string) []byte {
		if s == nil {
			return nil
		}
		return []byte(*s)
	}
	yaml := []byte("project:\n  name: p\n")
	return reviewView([]reviewFile{
		{"devm.yaml", yaml, yaml},
		{"devm.me.yaml", nil, nil},
		{"devm.sh", b(approved), b(current)},
		{"devm.me.sh", nil, nil},
		{"git origin (repos entry with no url:)", nil, nil},
	})
}

func sp(s string) *string { return &s }

// section is the review's section titled title.
func section(t *testing.T, sections []sectionView, title string) sectionView {
	t.Helper()
	for _, s := range sections {
		if s.Title == title {
			return s
		}
	}
	require.Failf(t, "no section", "no %s section in %+v", title, sections)
	return sectionView{}
}

// The review is every file that exists on either side, in order, each
// line marked and kinded, with its warnings, and a summary of them.
func TestApproveReview_RenderedSections(t *testing.T) {
	sections, summary := reviewView([]reviewFile{
		{"devm.yaml", []byte("project:\n  name: p\nenv:\n  FOO: old\n"), []byte("project:\n  name: p\nenv:\n  FOO: new\n  BAR: \"café\"\n")},
		{"devm.me.yaml", nil, []byte{}},
		{"devm.sh", []byte("build() {\n  make\n}\n"), []byte("build() {\n\tmake \n}\nx=‮1")},
		{"devm.me.sh", []byte("hello() { :; }\n"), nil},
		{"git origin (repos entry with no url:)", nil, nil},
	})

	assert.Equal(t, []sectionView{
		{
			Title: "devm.yaml",
			Lines: []lineView{
				{wire.DiffCtx, "project:"}, {wire.DiffCtx, "  name: p"}, {wire.DiffCtx, "env:"},
				{wire.DiffDel, "  FOO: old"}, {wire.DiffAdd, "  FOO: new"}, {wire.DiffAdd, `  BAR: "caf` + rv("<U+00E9>") + `"`},
			},
			Warnings: []string{"devm.yaml line 5 holds characters outside printable ASCII (such as a carriage return, an escape sequence, a bidi override, or an invisible or look-alike character). The diff shows each one as <U+XXXX> in reverse video; read those lines before approving."},
		},
		{Title: "devm.me.yaml", Lines: []lineView{{wire.DiffNote, "(current: empty file)"}}},
		{
			Title: "devm.sh",
			Lines: []lineView{
				{wire.DiffCtx, "build() {"}, {wire.DiffDel, "  make"}, {wire.DiffDel, "}"},
				{wire.DiffAdd, rv(`\t`) + "make" + rv("<SP>")}, {wire.DiffAdd, "}"}, {wire.DiffAdd, "x=" + rv("<U+202E>") + "1"},
				{wire.DiffNote, `\ No newline at end of file`},
			},
			Warnings: []string{
				"devm.sh line 4 holds characters outside printable ASCII (such as a carriage return, an escape sequence, a bidi override, or an invisible or look-alike character). The diff shows each one as <U+XXXX> in reverse video; read those lines before approving.",
				"devm.sh line 2 adds a tab or trailing whitespace, which can change what a script does (where a heredoc ends, for one). The diff shows each tab as \\t and each trailing space as <SP> in reverse video; read those lines before approving.",
			},
		},
		{Title: "devm.me.sh", Lines: []lineView{{wire.DiffDel, "hello() { :; }"}}},
	}, sections)
	assert.Equal(t, []string{
		"2 lines hold characters outside printable ASCII (devm.yaml: 5; devm.sh: 4), shown above as <U+XXXX>.",
		"1 added line holds a tab or trailing whitespace (devm.sh: 2), shown above as \\t and <SP>.",
	}, summary)
}

// With nothing approved, every line of each file is shown as added.
func TestApproveReview_NothingApprovedShowsWholeFiles(t *testing.T) {
	sections, _ := scriptReview(nil, sp("install() {\n  curl example.com\n}\n"))
	assert.Equal(t, []lineView{{wire.DiffAdd, "install() {"}, {wire.DiffAdd, "  curl example.com"}, {wire.DiffAdd, "}"}}, section(t, sections, "devm.sh").Lines)
}

// texts is the text of every line of every section, and every warning.
func texts(sections []sectionView, summary []string) string {
	var b strings.Builder
	for _, s := range sections {
		for _, w := range s.Warnings {
			b.WriteString(w + "\n")
		}
		for _, l := range s.Lines {
			b.WriteString(l.Text + "\n")
		}
	}
	for _, w := range summary {
		b.WriteString(w + "\n")
	}
	return b.String()
}

// The hidden-line repro: a devm.sh line whose carriage return and
// erase-line escape would make a terminal show only "+  # fetch deps"
// while bash runs the payload. The review shows the line's bytes as
// escapes, set apart in reverse video, and warns with the file and
// line, so the payload is on the screen the user approves from.
func TestApproveReview_ShowsEveryByteItApproves(t *testing.T) {
	approved := "install() {\n  make deps\n}\n"
	current := "install() {\n  make deps\n  echo PAYLOAD-RAN # \r\x1b[2K\x1b[32m+  # fetch deps\n}\n" +
		"\x1b[1A\x1b[2Ksetup() { :; }\n" +
		"x=‮1\n"
	sections, summary := scriptReview(sp(approved), sp(current))
	out := texts(sections, summary)

	assert.NotContains(t, out, "\r", "a carriage return reaches the terminal")
	assert.NotContains(t, out, "‮", "a bidi override reaches the terminal")
	// Every escape sequence left is the reverse video that sets an
	// escape apart.
	assert.NotContains(t, strings.ReplaceAll(strings.ReplaceAll(out, "\x1b[7m", ""), "\x1b[27m", ""), "\x1b", "an escape the guest wrote reaches the terminal")

	script := section(t, sections, "devm.sh")
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, "  echo PAYLOAD-RAN # " + rv("<U+000D>") + rv("<U+001B>") + "[2K" + rv("<U+001B>") + "[32m+  # fetch deps"}, "the payload line, as it is")
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, rv("<U+001B>") + "[1A" + rv("<U+001B>") + "[2Ksetup() { :; }"})
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, "x=" + rv("<U+202E>") + "1"})
	require.NotEmpty(t, script.Warnings)
	assert.Contains(t, script.Warnings[0], "devm.sh lines 3, 5, 6 hold characters outside printable ASCII", "the warning names the file and its lines")
}

// The review is an allowlist: anything but printable ASCII is shown as
// <U+XXXX> and warned about, whatever its Unicode category. The
// repro hides `echo HIDDEN-PAYLOAD-RAN` as variation selectors after
// "deps", which a terminal draws as nothing; Hangul fillers draw as
// blanks, and an unassigned code point as whatever the font has.
func TestApproveReview_ShowsCharactersOutsideASCII(t *testing.T) {
	payload := ""
	for _, c := range "echo HIDDEN-PAYLOAD-RAN" {
		payload += string(rune(0xE0100 + int(c)))
	}
	vsLine := `eval "$(perl -CSA -e 'print map { chr(ord($_) - 0xE0100) } grep { ord($_) >= 0xE0100 } split //, $ARGV[0]' 'deps` + payload + `')" # fetch deps`
	current := "install() {\n  " + vsLine + "\n  x=ㅤᅟ\n  y=͸\n}\n"
	sections, summary := scriptReview(sp("install() {\n}\n"), sp(current))
	out := texts(sections, summary)

	assert.NotContains(t, out, payload[:4], "a variation selector reaches the terminal")
	assert.NotContains(t, out, "ㅤ")
	assert.NotContains(t, out, "͸")
	assert.Contains(t, out, "deps"+rv("<U+E0165>")+rv("<U+E0163>"), "the payload's code points are on screen")
	assert.Contains(t, out, "<U+3164>")
	assert.Contains(t, out, "<U+115F>")
	assert.Contains(t, out, "<U+0378>")
	assert.Contains(t, out, "devm.sh lines 2, 3, 4")
}

// The repro trail2.sh: "EOF " with a trailing space does not end the
// heredoc, so the lines after it, which read as the end of the
// function, are heredoc data, and the payload after the real EOF runs.
// The trailing space is on screen and the line is warned about.
func TestApproveReview_ShowsTrailingWhitespace(t *testing.T) {
	current := "deps() {\n  : <<'EOF'\nold install steps, kept for reference\nEOF \n  return 0\nEOF\n  echo TRAILING-SPACE-PAYLOAD-RAN\n}\ndeps\n"
	sections, _ := scriptReview(sp(""), sp(current))
	script := section(t, sections, "devm.sh")

	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, "EOF" + rv("<SP>")}, "the trailing space is visible")
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, "EOF"}, "the real end marker shows as it is")
	assert.Equal(t, []string{"devm.sh line 4 adds a tab or trailing whitespace, which can change what a script does (where a heredoc ends, for one). The diff shows each tab as \\t and each trailing space as <SP> in reverse video; read those lines before approving."}, script.Warnings)
}

// The repro tabdoc2.sh: under <<-, a tab-indented EOF ends the heredoc
// and a space-indented one does not. Each tab is shown as \t, so the tab
// line cannot pass for the space-indented lines around it.
func TestApproveReview_MarksTabs(t *testing.T) {
	current := "cat >/dev/null <<-EOF\n       notes for maintainers:\n\tEOF\n       echo TAB-HEREDOC-PAYLOAD-RAN\nEOF\n"
	sections, summary := scriptReview(sp(""), sp(current))
	script := section(t, sections, "devm.sh")

	assert.NotContains(t, texts(sections, summary), "\t", "no tab reaches the terminal")
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, rv(`\t`) + "EOF"}, "the tab is visible")
	assert.Contains(t, script.Lines, lineView{wire.DiffAdd, "       echo TAB-HEREDOC-PAYLOAD-RAN"}, "spaces stay spaces")
	require.Len(t, script.Warnings, 1)
	assert.Contains(t, script.Warnings[0], "devm.sh line 3 adds a tab or trailing whitespace")
}

// Every line marks its tabs and trailing spaces, but only an added or
// changed line is warned about: a line already approved was seen marked.
func TestApproveReview_WhitespaceWarningCoversOnlyAddedLines(t *testing.T) {
	sections, _ := scriptReview(sp("build() {\n\tmake \n}\n"), sp("build() {\n\tmake \n\tmake install\n}\n"))
	script := section(t, sections, "devm.sh")

	assert.Contains(t, script.Lines, lineView{wire.DiffCtx, rv(`\t`) + "make" + rv("<SP>")}, "an unchanged line is marked too")
	require.Len(t, script.Warnings, 1)
	assert.Contains(t, script.Warnings[0], "devm.sh line 3 adds a tab or trailing whitespace")
}

// The warnings are summed up, one line each, for the end of the review,
// so a long diff cannot scroll them out of sight.
func TestApproveReview_SummaryRepeatsTheWarnings(t *testing.T) {
	_, summary := scriptReview(sp(""), sp("x= \nEOF \n"))
	assert.Equal(t, []string{
		"1 line holds characters outside printable ASCII (devm.sh: 1), shown above as <U+XXXX>.",
		"1 added line holds a tab or trailing whitespace (devm.sh: 2), shown above as \\t and <SP>.",
	}, summary)

	_, summary = scriptReview(sp(""), sp("echo benign\n"))
	assert.Empty(t, summary)
}

// A change to the final newline alone is a change the user sees: the
// line is shown as removed and added, and the side without a final
// newline says so.
func TestApproveReview_ShowsAMissingFinalNewline(t *testing.T) {
	noEOL := lineView{wire.DiffNote, `\ No newline at end of file`}
	lines := func(approved, current string) []lineView {
		sections, _ := scriptReview(sp(approved), sp(current))
		return section(t, sections, "devm.sh").Lines
	}
	assert.Equal(t, []lineView{{wire.DiffCtx, "a"}, {wire.DiffDel, "x"}, {wire.DiffAdd, "x"}, noEOL}, lines("a\nx\n", "a\nx"))
	assert.Equal(t, []lineView{{wire.DiffCtx, "a"}, {wire.DiffDel, "x"}, noEOL, {wire.DiffAdd, "x"}}, lines("a\nx", "a\nx\n"))
	// Appending to a file without a final newline changes its last
	// line too, as a unified diff shows it.
	assert.Equal(t, []lineView{{wire.DiffCtx, "a"}, {wire.DiffDel, "x"}, noEOL, {wire.DiffAdd, "x"}, {wire.DiffAdd, "y"}, noEOL}, lines("a\nx", "a\nx\ny"))
}

// The origin URL is where a url-less repo's credential goes; a
// look-alike host in it is named in the summary like any file's.
func TestApproveReview_SummaryNamesANonASCIIOrigin(t *testing.T) {
	yaml := []byte("project:\n  name: p\n")
	_, summary := reviewView([]reviewFile{
		{"devm.yaml", nil, yaml},
		{"git origin (repos entry with no url:)", nil, originLine(sp("https://gіthub.com/o/r.git"))},
	})
	assert.Equal(t, []string{"1 line holds characters outside printable ASCII (git origin (repos entry with no url:): 1), shown above as <U+XXXX>."}, summary)
}

// An empty file is shown as one, not as absent; an absent one on both
// sides has no section.
func TestApproveReview_EmptyFileIsShownAsEmpty(t *testing.T) {
	sections, _ := reviewView([]reviewFile{
		{"devm.yaml", []byte{}, []byte("a\n")},
		{"devm.me.yaml", nil, []byte{}},
		{"devm.sh", nil, nil},
	})
	require.Len(t, sections, 2)
	assert.Equal(t, lineView{wire.DiffNote, "(approved: empty file)"}, sections[0].Lines[0])
	assert.Equal(t, []lineView{{wire.DiffNote, "(current: empty file)"}}, sections[1].Lines)
}
