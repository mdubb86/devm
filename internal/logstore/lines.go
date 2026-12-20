package logstore

import (
	"bytes"
	"unicode/utf8"
)

// MaxLinePiece is the most of one line a single record carries, so a
// child writing a line with no end cannot make its reader buffer
// without bound.
const MaxLinePiece = 1 << 20

// LineSplitter cuts a stream of bytes into lines for records. A line
// over [MaxLinePiece] bytes is cut into pieces of at most that many,
// each cut backed off to the start of a character so no piece carries
// half of one; every piece after a line's first is marked continued.
// It is not safe for concurrent use.
type LineSplitter struct {
	buf       []byte
	continued bool
}

// Write adds p to the stream and calls emit with each piece it
// completes, without the newline. A piece is valid only during the call.
func (s *LineSplitter) Write(p []byte, emit func(piece []byte, continued bool)) {
	s.buf = append(s.buf, p...)
	buf := s.buf
	for {
		i := bytes.IndexByte(buf, '\n')
		if i > MaxLinePiece || (i < 0 && len(buf) > MaxLinePiece) {
			cut := MaxLinePiece
			for cut > MaxLinePiece-(utf8.UTFMax-1) && !utf8.RuneStart(buf[cut]) {
				cut--
			}
			s.emit(buf[:cut], emit)
			buf = buf[cut:]
			continue
		}
		if i < 0 {
			break
		}
		s.emit(buf[:i], emit)
		s.continued = false
		buf = buf[i+1:]
	}
	s.buf = s.buf[:copy(s.buf, buf)]
}

// Flush calls emit with the stream's last line when it has no newline.
func (s *LineSplitter) Flush(emit func(piece []byte, continued bool)) {
	if len(s.buf) > 0 {
		s.emit(s.buf, emit)
	}
	s.buf = s.buf[:0]
	s.continued = false
}

func (s *LineSplitter) emit(piece []byte, emit func(piece []byte, continued bool)) {
	emit(piece, s.continued)
	s.continued = true
}
