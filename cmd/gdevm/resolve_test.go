package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/porttest"
)

// TestResolveMain_HappyPath_PrintsDaemonResponse pins that resolve forwards
// the daemon body verbatim to stdout on a 200, and returns rc 0.
func TestResolveMain_HappyPath_PrintsDaemonResponse(t *testing.T) {
	var got resolveBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("/Users/michael/devm-state/proj/app/foo.txt\n"))
	}))
	defer srv.Close()

	var rc int
	stdout := captureStdout(t, func() {
		rc = runResolve([]string{"/home/devm/app/foo.txt"}, srv.URL)
	})
	assert.Equal(t, 0, rc)
	assert.Equal(t, "/Users/michael/devm-state/proj/app/foo.txt\n", stdout)
	assert.Equal(t, "/home/devm/app/foo.txt", got.GuestPath)
}

// TestResolveMain_RelativePath_Absolutized pins that a relative input
// is resolved against cwd before the body is posted — the daemon only
// accepts absolute guest paths.
func TestResolveMain_RelativePath_Absolutized(t *testing.T) {
	var got resolveBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	// macOS tempdirs sit behind /var -> /private/var; resolve the symlink
	// to compare against the form absolutizeGuestPath returns.
	resolved, err := filepath.EvalSymlinks(tmp)
	require.NoError(t, err)
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	require.NoError(t, os.Chdir(tmp))

	rc := runResolve([]string{"sub/foo.txt"}, srv.URL)
	assert.Equal(t, 0, rc)
	assert.Equal(t, filepath.Join(resolved, "sub/foo.txt"), got.GuestPath)
}

// TestResolveMain_Daemon404_Exits2 pins the exit-2 contract when the
// daemon reports the guest path is not inside any mirror.
func TestResolveMain_Daemon404_Exits2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "resolve: /x/y is not inside any known devm workspace", http.StatusNotFound)
	}))
	defer srv.Close()

	var rc int
	stderr := captureStderr(t, func() {
		rc = runResolve([]string{"/x/y"}, srv.URL)
	})
	assert.Equal(t, 2, rc)
	assert.Contains(t, stderr, "not inside any known devm workspace")
}

// TestResolveMain_DaemonUnreachable_Exits1 pins rc 1 for a transport
// error — a port nothing listens on reproduces it portably.
func TestResolveMain_DaemonUnreachable_Exits1(t *testing.T) {
	url := fmt.Sprintf("http://127.0.0.1:%d/resolve", porttest.Free(t))
	stderr := captureStderr(t, func() {
		rc := runResolve([]string{"/home/devm/foo"}, url)
		assert.Equal(t, 1, rc)
	})
	_ = stderr
}

// TestResolveMain_Help pins the -h/--help affordance prints the usage
// block to stdout and returns rc 0.
func TestResolveMain_Help(t *testing.T) {
	var rc int
	stdout := captureStdout(t, func() {
		rc = runResolve([]string{"--help"}, "http://ignored")
	})
	assert.Equal(t, 0, rc)
	assert.Contains(t, stdout, "usage: devm resolve <path>")
}

// TestResolveMain_RequiresPath pins that running without a path arg
// fails with rc 2 and names the missing arg.
func TestResolveMain_RequiresPath(t *testing.T) {
	stderr := captureStderr(t, func() {
		rc := runResolve(nil, "http://ignored")
		assert.Equal(t, 2, rc)
	})
	assert.Contains(t, stderr, "<path> is required")
}

// TestResolveMain_UnknownFlag pins that an unknown flag fails rc 2
// rather than being silently passed along to the daemon.
func TestResolveMain_UnknownFlag(t *testing.T) {
	stderr := captureStderr(t, func() {
		rc := runResolve([]string{"--bogus", "/x"}, "http://ignored")
		assert.Equal(t, 2, rc)
	})
	assert.Contains(t, stderr, "unknown flag")
}

// TestResolveMain_ExtraPositionalRejected pins that a second non-flag
// arg is refused rather than silently discarded.
func TestResolveMain_ExtraPositionalRejected(t *testing.T) {
	stderr := captureStderr(t, func() {
		rc := runResolve([]string{"/a", "/b"}, "http://ignored")
		assert.Equal(t, 2, rc)
	})
	assert.Contains(t, stderr, "unexpected extra arg")
}

// TestDoResolvePost_500Exit1 pins that a daemon 5xx is a transport-ish
// failure from the client's point of view: rc 1, not rc 2 (which is
// reserved for "path not in any mirror").
func TestDoResolvePost_500Exit1(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	stderr := captureStderr(t, func() {
		rc := doResolvePost(srv.URL, "/home/devm/foo")
		assert.Equal(t, 1, rc)
	})
	assert.True(t, strings.Contains(stderr, "boom") || strings.Contains(stderr, "500"), "stderr = %q", stderr)
}
