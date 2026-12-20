package operator

import (
	"bytes"
	"io"
	"log"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
)

// lockedBuffer is a bytes.Buffer safe to read while a handler goroutine
// writes to it.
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

// capturedInfo and capturedProblems are where the daemon's INFO, and
// WARN and ERROR, records go for the running test: captureLog and
// captureDaemonErrors each set one and keep the other, so a test can
// hold both.
var capturedInfo, capturedProblems io.Writer = io.Discard, io.Discard

// captureDaemonErrors routes the daemon's WARN and ERROR records into a
// buffer for the rest of the test.
func captureDaemonErrors(t *testing.T) *lockedBuffer {
	t.Helper()
	keepLogDefaults(t)
	buf := &lockedBuffer{}
	capturedProblems = buf
	daemonlog.SetSplitOutput(capturedInfo, capturedProblems)
	return buf
}

// captureLog routes the daemon's INFO records into a buffer for the
// rest of the test; goroutines the test started may write to it while
// the test reads.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	keepLogDefaults(t)
	buf := &lockedBuffer{}
	capturedInfo = buf
	daemonlog.SetSplitOutput(capturedInfo, capturedProblems)
	return buf
}

// keepLogDefaults puts back, when the test ends, the slog default, the
// log package's writer and flags, and the capture writers as they are
// now.
func keepLogDefaults(t *testing.T) {
	t.Helper()
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	info, problems := capturedInfo, capturedProblems
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
		capturedInfo, capturedProblems = info, problems
	})
}

// captureRecords makes the daemon's JSON handler, writing to a buffer,
// the slog default for the rest of the test, and returns what the
// buffer holds decoded, for a test asserting a record's project.
func captureRecords(t *testing.T) func() []logstore.Record {
	t.Helper()
	keepLogDefaults(t)
	buf := &lockedBuffer{}
	daemonlog.Install(buf, daemonlog.SourceDaemon)
	return func() []logstore.Record {
		t.Helper()
		var recs []logstore.Record
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			r, err := logstore.ParseRecord([]byte(line))
			require.NoError(t, err, line)
			recs = append(recs, r)
		}
		return recs
	}
}

// projectsOf lists the project ("" for none) of each record whose
// message contains fragment, failing t when no record does.
func projectsOf(t *testing.T, recs []logstore.Record, fragment string) []string {
	t.Helper()
	var got []string
	for _, r := range recs {
		if strings.Contains(r.Msg, fragment) {
			got = append(got, r.Project)
		}
	}
	require.NotEmpty(t, got, "no record contains %q", fragment)
	return got
}

// Each capture helper leaves the log defaults as the test found them,
// not pointed at stderr.
func TestCaptureHelpersRestoreTheLogDefaults(t *testing.T) {
	keepLogDefaults(t)
	mine := slog.New(slog.NewTextHandler(io.Discard, nil))
	slog.SetDefault(mine)
	log.SetOutput(io.Discard)
	log.SetFlags(log.Lmicroseconds)
	for name, capture := range map[string]func(*testing.T){
		"captureLog":          func(t *testing.T) { captureLog(t) },
		"captureDaemonErrors": func(t *testing.T) { captureDaemonErrors(t) },
		"captureRecords":      func(t *testing.T) { captureRecords(t) },
	} {
		t.Run(name, capture)
		assert.Same(t, mine, slog.Default(), name)
		assert.Equal(t, io.Discard, log.Writer(), name)
		assert.Equal(t, log.Lmicroseconds, log.Flags(), name)
		assert.Equal(t, io.Discard, capturedInfo, name)
		assert.Equal(t, io.Discard, capturedProblems, name)
	}
}
