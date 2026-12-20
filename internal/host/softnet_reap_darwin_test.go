package host

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// softnet runs only on macOS, and the lookup reads macOS lsof's -Fn
// name field (Linux lsof appends " type=STREAM" to a unix socket's).

func TestSoftnetControlSockOf(t *testing.T) {
	dir := sockDir(t)
	sock := filepath.Join(dir, "ctl.sock")
	serving, _ := startPerl(t, `use IO::Socket::UNIX; $| = 1;
		my $s = IO::Socket::UNIX->new(Type => SOCK_STREAM(), Local => $ARGV[0], Listen => 1) or die "$!";
		print "ready\n"; sleep 300`, sock)
	none, _ := startTermIgnoringSleep(t)
	lookup := softnetControlSockOf(context.Background(), dir)

	got, err := lookup(serving)
	require.NoError(t, err)
	assert.Equal(t, sock, got)

	got, err = lookup(none)
	require.NoError(t, err)
	assert.Empty(t, got)
}
