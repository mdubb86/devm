package host

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeExecPath is a shell script that stands in for an external tool
// (tart, mutagen). It is written and run once per test process, in
// TestMain, and every test reuses it, configured through the
// DEVM_FAKE_* environment variables useFakeExec sets.
//
// One shared, pre-run script rather than a fresh script per test: macOS
// assesses every newly created executable on its first exec, and those
// checks are queued machine-wide, so under parallel load a fresh script
// can take seconds to start and blow a test's wall-clock budget. The
// test binary itself (the os/exec helper-process pattern) is no
// alternative here: a -race binary takes about a second to start even
// when the machine is idle.
//
// This relies on macOS keeping its assessment of the script for the
// life of the test process, so only TestMain's run pays it. Stress runs
// (thousands of calls across 12 parallel processes) saw no slow call
// after the first, and no eviction of that assessment is known.
var fakeExecPath string

const fakeExecScript = `#!/bin/sh
if [ -n "$DEVM_FAKE_CALL_LOG" ]; then
	echo "$*" >> "$DEVM_FAKE_CALL_LOG"
fi
if [ -n "$DEVM_FAKE_ENV_PATH" ]; then
	eval "value=\${$DEVM_FAKE_ENV_KEY}"
	printf '%s=%s\n' "$DEVM_FAKE_ENV_KEY" "$value" > "$DEVM_FAKE_ENV_PATH"
fi
if [ -n "$DEVM_FAKE_DRAIN_STDIN" ]; then
	cat > /dev/null
fi
if [ -n "$DEVM_FAKE_WAIT_PATH" ]; then
	read _ < "$DEVM_FAKE_WAIT_PATH"
fi
if [ -n "$DEVM_FAKE_HANG" ]; then
	exec sleep 300
fi
if [ -n "$DEVM_FAKE_OUT_DIR" ] && [ $# -ge 2 ] && [ -f "$DEVM_FAKE_OUT_DIR/$1 $2" ]; then
	cat "$DEVM_FAKE_OUT_DIR/$1 $2"
elif [ -n "$DEVM_FAKE_OUT_DIR" ] && [ $# -ge 1 ] && [ -f "$DEVM_FAKE_OUT_DIR/$1" ]; then
	cat "$DEVM_FAKE_OUT_DIR/$1"
elif [ -n "$DEVM_FAKE_LOG" ]; then
	echo "$*" >> "$DEVM_FAKE_LOG"
fi
exit "${DEVM_FAKE_EXIT:-0}"
`

// testLocalZone is the package's local zone under test.
var testLocalZone = time.FixedZone("UTC-8", -8*60*60)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "host-fake-exec-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake exec: %v\n", err)
		os.Exit(2)
	}
	fakeExecPath = filepath.Join(dir, "fake-tool")
	if err := os.WriteFile(fakeExecPath, []byte(fakeExecScript), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "fake exec: %v\n", err)
		os.Exit(2)
	}
	// Pay the first-exec assessment here, outside any test's budget.
	if out, err := exec.Command(fakeExecPath).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "fake exec: first run: %v: %s\n", err, out)
		os.Exit(2)
	}
	// Every mutagen command a test reaches runs the fake, never the real
	// mutagen, which may start a daemon that outlives the test.
	mutagenEnsureFn = func(string) (string, error) { return fakeExecPath, nil }
	// The package runs in a fixed local zone that is not UTC, so a
	// golden carrying a local-time offset is the same on every machine.
	// It is set here, before any goroutine runs: swapping time.Local
	// inside a test races with every goroutine calling time.Now.
	time.Local = testLocalZone
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeExecSpec is what the fake tool does when run.
type fakeExecSpec struct {
	// Stdout maps the first argument, or the first two joined by a
	// space, to what the fake prints; the two-argument key wins.
	Stdout map[string]string
	// LogPath, when set, receives one line per call that matched no
	// Stdout key: the arguments joined by spaces.
	LogPath string
	// CallLogPath, when set, receives one line per call, whatever it
	// printed: the arguments joined by spaces.
	CallLogPath string
	// DrainStdin reads stdin to EOF, after the EnvPath write.
	DrainStdin bool
	// WaitPath, when set, makes the fake read one line from it (a FIFO
	// the test holds open) before going on, so a test can hold the fake
	// mid-call.
	WaitPath string
	// Hang blocks until the fake is killed, like a wedged guest agent.
	Hang bool
	// EnvKey and EnvPath, when set, first write "EnvKey=<value>\n" to
	// EnvPath; tests use it as a "the fake has started" signal.
	EnvKey  string
	EnvPath string
	// Exit is the fake's exit code.
	Exit int
}

// useFakeExec configures the fake tool per spec for the rest of the
// test and returns the path to run it by.
func useFakeExec(t *testing.T, spec fakeExecSpec) string {
	t.Helper()
	outDir := ""
	if len(spec.Stdout) > 0 {
		outDir = t.TempDir()
		for key, out := range spec.Stdout {
			require.NoError(t, os.WriteFile(filepath.Join(outDir, key), []byte(out), 0o600))
		}
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return ""
	}
	t.Setenv("DEVM_FAKE_OUT_DIR", outDir)
	t.Setenv("DEVM_FAKE_LOG", spec.LogPath)
	t.Setenv("DEVM_FAKE_CALL_LOG", spec.CallLogPath)
	t.Setenv("DEVM_FAKE_DRAIN_STDIN", flag(spec.DrainStdin))
	t.Setenv("DEVM_FAKE_WAIT_PATH", spec.WaitPath)
	t.Setenv("DEVM_FAKE_HANG", flag(spec.Hang))
	t.Setenv("DEVM_FAKE_ENV_KEY", spec.EnvKey)
	t.Setenv("DEVM_FAKE_ENV_PATH", spec.EnvPath)
	t.Setenv("DEVM_FAKE_EXIT", strconv.Itoa(spec.Exit))
	return fakeExecPath
}

// openTestFIFO creates a FIFO in a temp dir and holds it open
// read-write for the rest of the test; the fake tool writes to it or
// waits on it.
//
// Read-write, not read-only: on darwin, a read-only open of a FIFO can
// return EINTR (the Go runtime preempts with SIGURG) even after a
// writer has paired with it, written and closed. The failed open's
// cleanup drops the FIFO's last reader and discards the buffered line,
// and Go's retried open then waits for a writer that never comes. A
// read-write open counts as both ends, never blocks, and keeps
// anything written queued until it is read.
func openTestFIFO(t *testing.T, name string) (string, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return path, f
}
