package main

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPropose_RefusesInGuest pins that the guest's `devm propose` refuses
// with the exact message and exit 1, whatever the args. It holds no
// endpoint, so it has nothing to send a request to.
func TestPropose_RefusesInGuest(t *testing.T) {
	const want = "devm propose: edit devm.yaml on the Mac and run devm reconcile there; the guest has no copy to propose from\n"
	for _, args := range [][]string{nil, {"--reason", "x"}, {"--help"}} {
		var code int
		stderr := captureStderr(t, func() {
			code = proposeMain(args)
		})
		assert.Equal(t, 1, code, "args %v", args)
		assert.Equal(t, want, stderr, "args %v", args)
	}
}

// captureStderr redirects os.Stderr for the duration of fn and returns
// whatever it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	fn()
	w.Close()
	return <-done
}
