package logstore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

type piece struct {
	text      string
	continued bool
}

// split feeds writes to a splitter in order, then flushes it.
func split(writes ...string) []piece {
	var s LineSplitter
	var got []piece
	emit := func(p []byte, continued bool) {
		got = append(got, piece{string(p), continued})
	}
	for _, w := range writes {
		s.Write([]byte(w), emit)
	}
	s.Flush(emit)
	return got
}

func TestLineSplitter_LinesAcrossWrites(t *testing.T) {
	assert.Equal(t, []piece{{"one", false}, {"two", false}, {"", false}, {"three", false}},
		split("on", "e\ntw", "o\n\nthr", "ee\n"))
}

func TestLineSplitter_FlushEmitsUnterminatedLine(t *testing.T) {
	assert.Equal(t, []piece{{"a", false}, {"tail", false}}, split("a\ntail"))
}

func TestLineSplitter_LongLineCutIntoContinuedPieces(t *testing.T) {
	long := strings.Repeat("a", MaxLinePiece) + strings.Repeat("b", MaxLinePiece) + "c"
	assert.Equal(t, []piece{
		{strings.Repeat("a", MaxLinePiece), false},
		{strings.Repeat("b", MaxLinePiece), true},
		{"c", true},
		{"next", false},
	}, split(long+"\n", "next\n"))
}

func TestLineSplitter_LineOfExactlyMaxIsOnePiece(t *testing.T) {
	line := strings.Repeat("a", MaxLinePiece)
	assert.Equal(t, []piece{{line, false}}, split(line+"\n"))
}

// An unterminated line already cut keeps its continued mark at Flush.
func TestLineSplitter_FlushContinuesACutLine(t *testing.T) {
	assert.Equal(t, []piece{{strings.Repeat("a", MaxLinePiece), false}, {"tail", true}},
		split(strings.Repeat("a", MaxLinePiece)+"tail"))
}

func TestLineSplitter_CutBacksOffToCharacterStart(t *testing.T) {
	line := strings.Repeat("a", MaxLinePiece-1) + "é" + "tail"
	assert.Equal(t, []piece{
		{strings.Repeat("a", MaxLinePiece-1), false},
		{"étail", true},
	}, split(line+"\n"))
}
