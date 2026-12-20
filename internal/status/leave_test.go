package status

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// lockedBuffer is a bytes.Buffer the spinner's goroutine can write to
// while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ansi matches a terminal colour sequence.
var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// Leave ends the step on show with no mark: on a terminal its row keeps
// the label with neither ✓ nor ✗, and a later Stop marks nothing.
func TestPtermReporter_LeaveMarksNothing(t *testing.T) {
	out := &lockedBuffer{}
	r := &PtermReporter{out: out, spinnerOut: out}
	r.Step("stopping the vm", false)
	r.Leave()
	r.Stop()

	got := ansi.ReplaceAllString(out.String(), "")
	assert.Contains(t, got, "stopping the vm")
	assert.NotContains(t, got, "✓")
	assert.NotContains(t, got, "✗")
	assert.True(t, strings.HasSuffix(got, "stopping the vm\n"), "%q", got)
}

// Done steps still get their ✓, so the test above can tell Leave apart.
func TestPtermReporter_StopMarksDone(t *testing.T) {
	out := &lockedBuffer{}
	r := &PtermReporter{out: out, spinnerOut: out}
	r.Step("stopping the vm", false)
	r.Stop()
	assert.Contains(t, out.String(), "✓")
}

// In a plain transcript Leave adds nothing: the step's line stays as
// it was, neither done nor FAILED.
func TestPlainReporter_LeaveMarksNothing(t *testing.T) {
	var out bytes.Buffer
	r := &PlainReporter{Out: &out}
	r.Step("stopping the vm", false)
	r.Leave()
	r.Stop()
	assert.Equal(t, "[devm] stopping the vm\n", out.String())
}
