package host

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// A line a process that exited mid-walk left partial, or with a pid
// that is not a number, is skipped.
func TestParseGuestSessions(t *testing.T) {
	got := parseGuestSessions("42 bash pts/0 devm\n\n77 claude\nx bash pts/2 devm\n99999999999 bash pts/3 devm\n8 zsh pts/1 uid=1001\n")
	want := []*hostv1.GuestSession{
		{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"},
		{Pid: 8, Comm: "zsh", Tty: "pts/1", User: "uid=1001"},
	}
	require.Len(t, got, len(want))
	for i := range want {
		assert.True(t, proto.Equal(want[i], got[i]), "%d: %v", i, got[i])
	}
}

// exitGuest runs every command to code, writing stderr.
type exitGuest struct {
	code   int
	stderr string
}

func (g exitGuest) Run(_ context.Context, _ string, c guestexec.Command) (int, error) {
	if c.Stderr != nil {
		_, _ = c.Stderr.Write([]byte(g.stderr))
	}
	return g.code, nil
}

func TestProbeGuestSessions_Failures(t *testing.T) {
	_, err := probeGuestSessions(context.Background(), exitGuest{code: 2, stderr: "bash: oops\n"}, "p")
	assert.EqualError(t, err, "the session listing exited 2: bash: oops")

	gone := errors.New("guest agent gone")
	_, err = probeGuestSessions(context.Background(), &fakeSessionsGuest{err: gone}, "p")
	assert.ErrorIs(t, err, gone)
}
