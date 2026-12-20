package tart

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guestexec"
)

func TestGuestExecArgs(t *testing.T) {
	str := func(s string) *string { return &s }
	stdin := strings.NewReader("")
	for _, tc := range []struct {
		name    string
		c       guestexec.Command
		want    []string
		wantErr string
	}{
		{name: "plain", c: guestexec.Command{Argv: []string{"true"}}, want: []string{"exec", "p", "true"}},
		{name: "stdin", c: guestexec.Command{Argv: []string{"true"}, Stdin: stdin}, want: []string{"exec", "-i", "p", "true"}},
		{name: "root", c: guestexec.Command{Argv: []string{"true"}, User: str("root")}, want: []string{"exec", "p", "sudo", "-n", "true"}},
		{name: "other user", c: guestexec.Command{Argv: []string{"true"}, User: str("app")}, want: []string{"exec", "p", "sudo", "-n", "-u", "app", "true"}},
		{name: "env and dir", c: guestexec.Command{Argv: []string{"true"}, Env: map[string]string{"B": "2", "A": "1"}, Dir: str("/w")}, want: []string{"exec", "p", "env", "-C", "/w", "A=1", "B=2", "true"}},
		{name: "env only", c: guestexec.Command{Argv: []string{"true"}, Env: map[string]string{"A": "1"}}, want: []string{"exec", "p", "env", "A=1", "true"}},
		{name: "sudo before env", c: guestexec.Command{Argv: []string{"true"}, User: str("root"), Dir: str("/w")}, want: []string{"exec", "p", "sudo", "-n", "env", "-C", "/w", "true"}},
		{name: "empty argv", c: guestexec.Command{}, wantErr: "empty argv"},
		{name: "empty env name", c: guestexec.Command{Argv: []string{"true"}, Env: map[string]string{"": "1"}}, wantErr: "invalid environment variable name"},
		{name: "env name with =", c: guestexec.Command{Argv: []string{"true"}, Env: map[string]string{"A=B": "1"}}, wantErr: "invalid environment variable name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := guestExecArgs("p", tc.c)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// fakeTartAt writes a fake tart binary with body into a temp dir and
// returns a Tart that runs it.
func fakeTartAt(t *testing.T, body string) *Tart {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tart")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return &Tart{Path: path}
}

func TestGuestExecRunCopiesOutputAndExitCode(t *testing.T) {
	tr := fakeTartAt(t, `echo "args:$*"; cat; echo oops >&2; exit 3`)
	var out, errOut bytes.Buffer
	code, err := NewGuestExec(tr).Run(context.Background(), "p", guestexec.Command{
		Argv: []string{"true"}, Stdin: strings.NewReader("in\n"), Stdout: &out, Stderr: &errOut,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, "args:exec -i p true\nin\n", out.String())
	assert.Equal(t, "oops\n", errOut.String())
}

func TestGuestExecRunReportsTransportError(t *testing.T) {
	tr := fakeTartAt(t, `echo "Error: Transport became inactive" >&2; exit 1`)
	var errOut bytes.Buffer
	code, err := NewGuestExec(tr).Run(context.Background(), "p", guestexec.Command{Argv: []string{"true"}, Stderr: &errOut})
	var te *guestexec.TransportError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, "p", te.Project)
	assert.Contains(t, te.Stderr, "Transport became inactive")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut.String(), "Transport became inactive")
}

// tart writes its transport error last, after whatever the guest
// command wrote to stderr; the marker is still seen.
func TestGuestExecRunSeesTransportMarkerAfterLongStderr(t *testing.T) {
	tr := fakeTartAt(t, `head -c 200000 /dev/zero >&2; echo "unavailable (14)" >&2; exit 1`)
	_, err := NewGuestExec(tr).Run(context.Background(), "p", guestexec.Command{Argv: []string{"true"}})
	var te *guestexec.TransportError
	require.ErrorAs(t, err, &te)
}

func TestGuestExecRunKilledByContext(t *testing.T) {
	tr := fakeTartAt(t, `exec sleep 30`)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	code, err := NewGuestExec(tr).Run(ctx, "p", guestexec.Command{Argv: []string{"true"}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, -1, code)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestTailBufferKeepsTheLastBytes(t *testing.T) {
	b := &tailBuffer{limit: 4}
	for _, p := range []string{"ab", "cdef", "ghijk", "l"} {
		_, err := b.Write([]byte(p))
		require.NoError(t, err)
		assert.Less(t, len(b.buf), 2*b.limit)
	}
	assert.Equal(t, "ijkl", b.String())
}
