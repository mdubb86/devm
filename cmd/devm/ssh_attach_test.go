package main

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guestpath"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
)

func TestSSHFlags_FollowStdin(t *testing.T) {
	base := []string{"ssh", "-F", "/cfg", "-o", "LogLevel=ERROR"}
	for _, tc := range []struct {
		label string
		stdin stdinKind
		flags []string
	}{
		{"a terminal gets a PTY", stdinTerminal, []string{"-t"}},
		{"/dev/null is not read", stdinNull, []string{"-n"}},
		{"a pipe is passed through", stdinPipe, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			want := append(append(append([]string{}, base...), tc.flags...), "devm-p", "remote")
			assert.Equal(t, want, sshArgv("/cfg", "devm-p", tc.stdin, nil, "remote"))
		})
	}
}

func TestSSHArgv_SendsEachForwardedName(t *testing.T) {
	assert.Equal(t,
		[]string{"ssh", "-F", "/cfg", "-o", "LogLevel=ERROR", "-o", "SendEnv=TERM", "-o", "SendEnv=LANG", "-t", "devm-p", "remote"},
		sshArgv("/cfg", "devm-p", stdinTerminal, []string{"TERM", "LANG"}, "remote"))
}

func TestSSHEnv_DropsEmptyForwardedNames(t *testing.T) {
	env, sendEnv := sshEnv([]string{"PATH=/bin", "LC_ALL=", "TERM=xterm", "LANG=en_US.UTF-8", "EMPTY="})
	assert.Equal(t, []string{"PATH=/bin", "TERM=xterm", "LANG=en_US.UTF-8", "EMPTY="}, env,
		"an empty forwarded name is removed; other names are kept as they are")
	assert.Equal(t, []string{"TERM", "LANG"}, sendEnv, "in forwardEnv order")
}

func TestClassifyStdin(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { devNull.Close() })

	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { r.Close(); w.Close() })

	path := filepath.Join(t.TempDir(), "in")
	require.NoError(t, os.WriteFile(path, []byte("hi\n"), 0o644))
	file, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { file.Close() })

	for _, tc := range []struct {
		label string
		f     *os.File
		want  stdinKind
	}{
		{"dev null", devNull, stdinNull},
		{"pipe", r, stdinPipe},
		{"regular file", file, stdinPipe},
	} {
		t.Run(tc.label, func(t *testing.T) {
			got, err := classifyStdin(tc.f)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	// A shell's `<&-` never reaches this: the Go runtime reopens a
	// closed fd 0 on /dev/null at startup.
	closed, err := os.Open(path)
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	_, err = classifyStdin(closed)
	require.Error(t, err, "an unreadable stdin fails instead of guessing")
	assert.Contains(t, err.Error(), "stat stdin")
}

// TestRemoteCommand_QuotesEveryArgument runs the remote command through
// a local sh, with the wrapper replaced by a program that prints its
// terminfo blob and argv: every argument must arrive as it was given,
// with nothing expanded.
func TestRemoteCommand_QuotesEveryArgument(t *testing.T) {
	args := []string{"a b", "", "$HOME", "x;y", "it's", "line1\nline2", "*"}
	printer := `sh -c 'printf "%s\0" "${DEVM_TERMINFO_BLOB-unset}" "$@"' sh`
	blob := base64.StdEncoding.EncodeToString([]byte("xterm-x|a terminal\n"))
	for _, tc := range []struct {
		label, blob, wantPrefix, wantBlob string
	}{
		{"without terminfo", "", guestpath.Wrapper + " ", "unset"},
		{"with terminfo", blob, "DEVM_TERMINFO_BLOB=" + blob + " " + guestpath.Wrapper + " ", blob},
	} {
		t.Run(tc.label, func(t *testing.T) {
			remote := remoteCommand(tc.blob, "printf", args)
			require.True(t, strings.HasPrefix(remote, tc.wantPrefix), remote)
			script := strings.Replace(remote, guestpath.Wrapper, printer, 1)
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "HOME=/must-not-expand")
			out, err := cmd.Output()
			require.NoError(t, err)
			got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
			assert.Equal(t, append([]string{tc.wantBlob, "printf"}, args...), got)
		})
	}
}

// TestShellExecsSSH_ReplacesProcess runs `devm shell` against a daemon
// whose project is fully started: the CLI hands the terminal to ssh,
// once, with the host's ssh_config and alias, and prints nothing beyond
// its status lines (ssh's exit code is the command's).
func TestShellExecsSSH_ReplacesProcess(t *testing.T) {
	ops := startAttachDaemon(t)
	ops.Provisioned = true
	stdinFrom(t, os.DevNull)
	for _, k := range forwardEnv {
		t.Setenv(k, "")
	}

	type call struct {
		argv0     string
		argv, env []string
	}
	var calls []call
	orig := execSSH
	execSSH = func(argv0 string, argv, env []string) error {
		calls = append(calls, call{argv0, argv, env})
		return nil
	}
	t.Cleanup(func() { execSSH = orig })

	shellCmd.SetContext(t.Context())
	var err error
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { err = shellCmd.RunE(shellCmd, nil) })
	})
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Equal(t, "[devm] attaching to running vm\n[devm] ready\n", stderr,
		"stderr carries the status lines alone")

	require.Len(t, calls, 1)
	sshPath, err := exec.LookPath("ssh")
	require.NoError(t, err)
	assert.Equal(t, sshPath, calls[0].argv0)
	assert.Equal(t, []string{"ssh", "-F", sshconfig.Path(identity.Prod), "-o", "LogLevel=ERROR", "-n", "devm-p", guestpath.Wrapper + " 'bash'"}, calls[0].argv)
	for _, kv := range calls[0].env {
		name, _, _ := strings.Cut(kv, "=")
		assert.NotContains(t, forwardEnv, name, "an empty forwarded name reaches ssh")
	}
	written, err := os.ReadFile(sshconfig.Path(identity.Prod))
	require.NoError(t, err, "the daemon writes the ssh entry before ssh runs")
	assert.Contains(t, strings.Split(string(written), "\n"), "Host devm-p")
}

// stdinFrom points os.Stdin at path until the test ends.
func stdinFrom(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = orig; f.Close() })
}

func TestCaptureHostTerminfo_EmptyTermReturnsEmpty(t *testing.T) {
	t.Setenv("TERM", "")
	assert.Equal(t, "", captureHostTerminfo())
}

func TestCaptureHostTerminfo_UnknownTermReturnsEmpty(t *testing.T) {
	t.Setenv("TERM", "this-terminal-does-not-exist-xyzzy")
	assert.Equal(t, "", captureHostTerminfo())
}

func TestCaptureHostTerminfo_KnownTermReturnsBase64Source(t *testing.T) {
	// xterm-256color is on essentially every machine that has infocmp.
	t.Setenv("TERM", "xterm-256color")
	got := captureHostTerminfo()
	if got == "" {
		t.Skip("host has no infocmp / no xterm-256color entry — can't exercise")
	}
	decoded, err := base64.StdEncoding.DecodeString(got)
	require.NoError(t, err, "captured blob must decode as base64")
	assert.Contains(t, string(decoded), "xterm-256color", "decoded blob must mention the terminal name")
}
