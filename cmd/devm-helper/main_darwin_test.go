package main

import (
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// A wildcard listener on the port (macOS Remote Login's sshd on *:22)
// does not hold a specific address: the bind beside it succeeds, so
// the pool-IP check does not count it as in use.
func TestBindTCP_BesideAWildcardListenerSucceeds(t *testing.T) {
	wild, err := net.Listen("tcp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer wild.Close()
	port := wild.Addr().(*net.TCPAddr).Port

	fd, err := bindTCP("127.0.0.1", port)
	require.NoError(t, err)
	require.NoError(t, syscall.Close(fd))
}
