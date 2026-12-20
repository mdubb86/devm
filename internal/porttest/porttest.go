// Package porttest gives tests loopback TCP ports chosen by the kernel
// at the moment they are needed, so no test guesses that a fixed port is
// free: on a busy machine a guessed port can belong to anything, another
// test's listener included.
package porttest

import (
	"net"
	"testing"
)

// Free returns a 127.0.0.1 TCP port that nothing listens on: the kernel
// hands the test an unused one, which it closes at once. A caller that
// needs a refused connection dials it; one that needs a server's port
// passes it to the server. Holding the port bound without listening
// would keep it free for good, but macOS drops a connection to such a
// port silently instead of refusing it.
func Free(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("porttest: listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("porttest: close: %v", err)
	}
	return port
}
