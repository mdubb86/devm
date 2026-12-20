package guestexec

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shortenRetryDelay(t *testing.T) {
	old := retryTransportDelay
	retryTransportDelay = time.Millisecond
	t.Cleanup(func() { retryTransportDelay = old })
}

// fakeGuest answers each Run with the next of results.
type fakeGuest struct {
	results []fakeResult
	calls   int
}

type fakeResult struct {
	code int
	err  error
}

func (f *fakeGuest) Run(_ context.Context, _ string, _ Command) (int, error) {
	r := f.results[f.calls]
	f.calls++
	return r.code, r.err
}

func TestRunRetryTransportRetriesOnce(t *testing.T) {
	shortenRetryDelay(t)
	g := &fakeGuest{results: []fakeResult{
		{code: 1, err: &TransportError{Project: "p", Stderr: "Transport became inactive"}},
		{code: 0},
	}}
	code, err := RunRetryTransport(context.Background(), g, "p", Command{Argv: []string{"true"}})
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, 2, g.calls)
}

func TestRunRetryTransportDoesNotRetryAGuestFailure(t *testing.T) {
	g := &fakeGuest{results: []fakeResult{{code: 3}}}
	code, err := RunRetryTransport(context.Background(), g, "p", Command{Argv: []string{"false"}})
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, 1, g.calls)
}

func TestRunRetryTransportRefusesStdin(t *testing.T) {
	g := &fakeGuest{}
	_, err := RunRetryTransport(context.Background(), g, "p", Command{Argv: []string{"cat"}, Stdin: strings.NewReader("x")})
	require.ErrorContains(t, err, "stdin")
	assert.Equal(t, 0, g.calls)
}

// A retried command's writers would get the first run's output as
// well as the second's, so a command with any is refused.
func TestRunRetryTransportRefusesOutputWriters(t *testing.T) {
	for name, c := range map[string]Command{
		"stdout": {Argv: []string{"true"}, Stdout: io.Discard},
		"stderr": {Argv: []string{"true"}, Stderr: io.Discard},
	} {
		t.Run(name, func(t *testing.T) {
			g := &fakeGuest{}
			_, err := RunRetryTransport(context.Background(), g, "p", c)
			require.ErrorContains(t, err, "output writers")
			assert.Equal(t, 0, g.calls)
		})
	}
}

func TestRunRetryTransportStopsWaitingWhenCancelled(t *testing.T) {
	g := &fakeGuest{results: []fakeResult{{code: 1, err: &TransportError{Project: "p"}}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := RunRetryTransport(ctx, g, "p", Command{Argv: []string{"true"}})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, g.calls)
}

func TestLineWriterSplitsAndFlushes(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(l string) { lines = append(lines, l) })
	_, err := w.Write([]byte("a\nb"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	assert.Equal(t, []string{"a", "b"}, lines)
}

func TestLineWriterJoinsLinesAcrossWrites(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(l string) { lines = append(lines, l) })
	for _, p := range []string{"he", "llo\nwor", "ld\n"} {
		_, err := w.Write([]byte(p))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	assert.Equal(t, []string{"hello", "world"}, lines)
}

func TestLineWriterTooLong(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(l string) { lines = append(lines, l) })
	long := strings.Repeat("x", lineLimit+1) + "\n"
	n, err := w.Write([]byte(long))
	require.NoError(t, err)
	assert.Equal(t, len(long), n, "the rest of the input is still consumed")
	_, err = w.Write([]byte("ok\n"))
	require.NoError(t, err)
	var tooLong *LineTooLongError
	require.ErrorAs(t, w.Close(), &tooLong)
	assert.Equal(t, lineLimit, tooLong.Limit)
	assert.Equal(t, []string{"ok"}, lines)
}

// A line exactly at the limit is delivered.
func TestLineWriterLineAtLimit(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(l string) { lines = append(lines, l) })
	_, err := w.Write([]byte(strings.Repeat("x", lineLimit) + "\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Len(t, lines, 1)
	assert.Len(t, lines[0], lineLimit)
}

// As a command's stdout, the writer keeps reading past an over-long
// line: the command is not cut off and its later lines arrive.
func TestLineWriterAsCommandStdout(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(l string) { lines = append(lines, l) })
	cmd := exec.Command("sh", "-c", `head -c 1100000 /dev/zero | tr "\0" x; echo; echo ok`)
	cmd.Stdout = w
	require.NoError(t, cmd.Run())
	var tooLong *LineTooLongError
	require.ErrorAs(t, w.Close(), &tooLong)
	assert.Equal(t, []string{"ok"}, lines)
}
