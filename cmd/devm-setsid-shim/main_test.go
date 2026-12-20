package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/setsidshim/shimargs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestShim_ChildRunsInNewSession proves the shim's core promise:
// the target process is in a different session (SID) than the shim
// itself. Without Setsid, both would share the caller's session
// and launchctl bootout of a parent daemon would kill both.
//
// Session id is checked via unix.Getsid rather than `ps`: on this
// platform's BSD ps, the SESS column (the closest analog to GNU ps's
// `sid` keyword, which BSD ps doesn't have at all) reports a stale/
// unpopulated 0 for every process, making it useless as a signal here.
func TestShim_ChildRunsInNewSession(t *testing.T) {
	shim := buildShim(t)

	// Target: a shell that writes its own PID ($$) then idles, so the
	// test can read the PID and query its session id directly.
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := shimCmd(t, shim, "sh", "-c", "echo $$ > "+pidFile+"; sleep 5")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	childPID := readPID(t, pidFile)

	childSID, err := unix.Getsid(childPID)
	require.NoError(t, err)

	ownSID, err := unix.Getsid(0)
	require.NoError(t, err)

	assert.NotEqual(t, ownSID, childSID,
		"child SID (%d) must differ from parent SID (%d) — Setsid didn't detach",
		childSID, ownSID)
}

// TestShim_PropagatesExitCode: iron-proxy exit codes must reach pexec
// so OnUnexpectedExit / backoff can react correctly.
func TestShim_PropagatesExitCode(t *testing.T) {
	shim := buildShim(t)

	cmd := shimCmd(t, shim, "sh", "-c", "exit 42")
	err := cmd.Run()
	require.Error(t, err)
	exitErr, ok := err.(*exec.ExitError)
	require.True(t, ok, "expected *exec.ExitError, got %T: %v", err, err)
	assert.Equal(t, 42, exitErr.ExitCode())
}

// TestShim_UsageErrors: a command line without the store, the source,
// the -- or a child exits non-zero with the usage, and starts nothing.
func TestShim_UsageErrors(t *testing.T) {
	shim := buildShim(t)
	store := filepath.Join(t.TempDir(), "store")
	for name, args := range map[string][]string{
		"no args":      nil,
		"no store":     {"--source", "s", "--", "true"},
		"no source":    {"--log-store", store, "--", "true"},
		"no separator": {"--log-store", store, "--source", "s", "true"},
		"no child":     {"--log-store", store, "--source", "s", "--"},
		"stray arg":    {"--log-store", store, "--source", "s", "x", "--", "true"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := exec.Command(shim, args...).CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.NotEqual(t, 0, exitErr.ExitCode())
			assert.Contains(t, string(out), "usage: devm-setsid-shim --log-store DIR")
			_, serr := os.Stat(store)
			assert.ErrorIs(t, serr, os.ErrNotExist, "a usage error opened the store")
		})
	}
}

// A flag's value may be "--": the child starts after the "--" that
// ends the flags, not at the first "--" anywhere.
func TestParseArgs_FlagValueIsSeparator(t *testing.T) {
	c, err := parseArgs([]string{"--log-store", "st", "--project", "--", "--source", "s", "--", "child", "--", "x"})
	require.NoError(t, err)
	assert.Equal(t, config{store: "st", source: "s", project: "--", child: []string{"child", "--", "x"}}, c)
}

// A "--" taken as a flag's value does not also end the flags.
func TestParseArgs_SeparatorOnlyAsFlagValue(t *testing.T) {
	_, err := parseArgs([]string{"--log-store", "st", "--source", "--", "child"})
	assert.ErrorContains(t, err, `unexpected argument "child" before --`)
	_, err = parseArgs([]string{"--log-store", "st", "--source", "--"})
	assert.ErrorContains(t, err, "missing -- before the child command")
}

// The argument list devm starts the shim with parses back to what it
// was built from.
func TestParseArgs_ReadsWhatShimargsBuilds(t *testing.T) {
	c, err := parseArgs(shimargs.Args("/s", "iron-proxy", "p", []string{"/bin/x", "--", "-a"}))
	require.NoError(t, err)
	assert.Equal(t, config{store: "/s", source: "iron-proxy", project: "p", child: []string{"/bin/x", "--", "-a"}}, c)
	c, err = parseArgs(shimargs.Args("/s", "mutagen", "", []string{"/bin/x"}))
	require.NoError(t, err)
	assert.Equal(t, config{store: "/s", source: "mutagen", child: []string{"/bin/x"}}, c)
}

func TestParseArgs_MissingSeparator(t *testing.T) {
	_, err := parseArgs([]string{"--log-store", "st", "--source", "s", "child"})
	assert.ErrorContains(t, err, `unexpected argument "child" before --`)
}

// TestShim_ChildSurvivesShimDeath proves the shim's core job: when
// the shim itself dies (SIGKILL — mirrors launchctl bootout killing
// the daemon), the child it spawned continues running because it's
// in a new session, detached from the shim's process tree.
//
// Without the shim's Setsid: killing the shim would take the child
// with it (same session cleanup).
func TestShim_ChildSurvivesShimDeath(t *testing.T) {
	shim := buildShim(t)

	// Launch shim with a sleep long enough to observe post-shim-death survival.
	cmd := shimCmd(t, shim, "sleep", "30")
	require.NoError(t, cmd.Start())
	// Kill the shim on any early-exit path so a poll timeout doesn't
	// leave a shim that eventually spawns a `sleep 30` orphan that
	// lingers 30s and contributes to load in subsequent tests.
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	// Find the sleep child (grandchild from shim's exec.Cmd perspective).
	// The shim is `cmd.Process.Pid`; the sleep child is a child OF the shim.
	// Under `go test ./...` peak fork storm, macOS deprioritises freshly-
	// forked processes and the shim can take several seconds just to run
	// Go's runtime init before it ever reaches its own fork/exec of the
	// sleep child. A 10s budget stays tight enough to catch a genuinely
	// hung shim (it would never spawn) while surviving load-driven
	// scheduler starvation.
	var childPID int
	deadlineStart := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadlineStart) {
		childPID = findSleepChildOf(t, cmd.Process.Pid)
		if childPID != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NotZero(t, childPID, "expected to find sleep child of shim %d", cmd.Process.Pid)

	// Sanity: child is alive.
	require.NoError(t, syscall.Kill(childPID, 0), "child should be alive before shim killed")

	// Verify child is in a different session — sanity that setsid ran.
	shimSID, _ := unix.Getsid(cmd.Process.Pid)
	childSID, _ := unix.Getsid(childPID)
	require.NotEqual(t, shimSID, childSID,
		"shim SID=%d child SID=%d — setsid didn't detach the child", shimSID, childSID)

	// SIGKILL the shim — mirrors what launchctl bootout does to the devm daemon.
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()

	// Poll: child should still be alive. If we don't detach via setsid,
	// the child would die with the shim. With setsid, child survives.
	// Give it a couple of seconds; polling accounts for scheduling jitter.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			t.Fatalf("child (pid %d) died with shim: %v — setsid detach failed", childPID, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Cleanup: kill the child (it's a real sleep process now orphaned to launchd).
	_ = syscall.Kill(childPID, syscall.SIGTERM)
}

// TestShim_IgnoresSIGTERM: the shim's contract post-fix — it MUST
// ignore SIGTERM (and HUP/INT/QUIT) and MUST NOT forward it to the
// child. When launchctl bootout tears down the daemon, launchd
// walks the daemon's session and delivers SIGTERM to every
// descendant sharing that session, including this shim. If the
// shim exits (Go's default) or forwards (the pre-fix behavior),
// iron-proxy dies on every devm install/upgrade — the exact bug
// buzztrack/everstone observed. Post-fix: shim keeps running,
// child keeps running.
func TestShim_IgnoresSIGTERM(t *testing.T) {
	shim := buildShim(t)

	// Same probe shape as TestShim_ChildSurvivesShimDeath.
	cmd := shimCmd(t, shim, "sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// Under `go test ./...` load, the shim can take multi-seconds to
	// finish Go runtime init before spawning its own child; see
	// TestShim_ChildSurvivesShimDeath for the same budget rationale.
	var childPID int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		childPID = findSleepChildOf(t, cmd.Process.Pid)
		if childPID != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NotZero(t, childPID, "expected sleep child of shim %d", cmd.Process.Pid)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGTERM) })

	// SIGTERM the shim — mirrors launchd's bootout signaling the shim
	// as a descendant of the daemon's session.
	require.NoError(t, syscall.Kill(cmd.Process.Pid, syscall.SIGTERM))

	// Poll for a second: BOTH shim and child must remain alive.
	// A pre-fix shim would exit here (Go default = die on SIGTERM),
	// and its old forwarding goroutine would have also SIGTERMed the
	// child (which sleep respects → dies).
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
			t.Fatalf("shim (pid %d) exited on SIGTERM — should have ignored it: %v",
				cmd.Process.Pid, err)
		}
		if err := syscall.Kill(childPID, 0); err != nil {
			t.Fatalf("child (pid %d) died — shim must NOT forward SIGTERM: %v",
				childPID, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestShim_ChildSurvivesADeadStderrAndAFailedStore pins the invariant
// that once killed iron-proxy on every daemon restart: whatever the
// shim's own stdio and store do, the child's writes always complete.
// The shim's stdout and stderr are a pipe whose read-end is closed, as
// the daemon's death leaves it, and the store cannot be opened, so the
// shim's report of that hits a broken pipe. The child writes
// continuously; it must stay alive.
func TestShim_ChildSurvivesADeadStderrAndAFailedStore(t *testing.T) {
	shim := buildShim(t)

	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, r.Close())
	t.Cleanup(func() { _ = w.Close() })

	cmd := exec.Command(shim, "--log-store", unopenableStore(t), "--source", "s", "--", "yes", "tick")
	cmd.Stdout = w
	cmd.Stderr = w
	require.NoError(t, cmd.Start())
	_ = w.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	// Same 10s start budget as TestShim_ChildSurvivesShimDeath.
	var childPID int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		childPID = findNamedChildOf(t, cmd.Process.Pid, "yes")
		if childPID != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NotZero(t, childPID, "expected `yes` child of shim %d", cmd.Process.Pid)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPID, 0); err != nil {
			t.Fatalf("child (pid %d) died: %v — the shim stopped draining it", childPID, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestShim_WritesTheChildsLinesToTheStore: each line the child writes
// on stdout or stderr is one INFO record in the store, with the line as
// msg and the source and project the shim was given. A 3 MiB line is
// three records in order, the second and third marked continued, and
// the line after it is whole again.
func TestShim_WritesTheChildsLinesToTheStore(t *testing.T) {
	shim := buildShim(t)
	store := filepath.Join(t.TempDir(), "store")
	child := fmt.Sprintf("echo out-1; echo err-1 >&2; head -c %d /dev/zero | tr '\\0' x; echo; echo out-2; printf tail", 3<<20)

	cmd := exec.Command(shim, "--log-store", store, "--source", "iron-proxy", "--project", "web", "--", "sh", "-c", child)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "shim stderr: %s", stderr.String())
	assert.Empty(t, stderr.String())

	records, _, err := logstore.Since(store, time.Time{}, nil)
	require.NoError(t, err)
	var stdout, errs []logstore.Record
	for _, r := range records {
		assert.Equal(t, "INFO", r.Level)
		assert.Equal(t, "iron-proxy", r.Source)
		assert.Equal(t, "web", r.Project)
		if strings.HasPrefix(r.Msg, "err-") {
			errs = append(errs, r)
		} else {
			stdout = append(stdout, r)
		}
	}
	require.Len(t, errs, 1)
	assert.Equal(t, "err-1", errs[0].Msg)
	assert.Empty(t, errs[0].Attrs)

	require.Len(t, stdout, 6)
	assert.Equal(t, "out-1", stdout[0].Msg)
	for i, piece := range stdout[1:4] {
		assert.Equal(t, strings.Repeat("x", 1<<20), piece.Msg, "piece %d", i)
		if i == 0 {
			assert.Empty(t, piece.Attrs, "the first piece is marked continued")
		} else {
			assert.Equal(t, map[string]any{"continued": true}, piece.Attrs, "piece %d", i)
		}
	}
	assert.Equal(t, "out-2", stdout[4].Msg)
	assert.Empty(t, stdout[4].Attrs, "the line after the long one is marked continued")
	assert.Equal(t, "tail", stdout[5].Msg, "a last line with no newline is lost")

	info, err := os.Stat(store)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

// TestShim_WithoutProject: a shim given no project writes records with
// no project key.
func TestShim_WithoutProject(t *testing.T) {
	shim := buildShim(t)
	store := filepath.Join(t.TempDir(), "store")
	require.NoError(t, exec.Command(shim, "--log-store", store, "--source", "mutagen", "--", "echo", "hi").Run())

	records, _, err := logstore.Since(store, time.Time{}, nil)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, "hi", records[0].Msg)
	assert.Equal(t, "mutagen", records[0].Source)
	assert.NotContains(t, string(records[0].Raw), `"project"`)
}

// TestShim_WaitsForThePreviousShimsStore: a shim started while the
// previous run's shim still holds the store waits for it to exit, then
// writes its child's lines after the previous child's.
func TestShim_WaitsForThePreviousShimsStore(t *testing.T) {
	shim := buildShim(t)
	tmp := t.TempDir()
	store := filepath.Join(tmp, "store")
	release := filepath.Join(tmp, "release")

	first := exec.Command(shim, "--log-store", store, "--source", "s", "--", "sh", "-c",
		"echo first; while [ ! -e "+release+" ]; do sleep 0.01; done")
	require.NoError(t, first.Start())
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Wait() }()
	t.Cleanup(func() { _ = first.Process.Kill() })
	require.Eventually(t, func() bool {
		records, _, err := logstore.Since(store, time.Time{}, nil)
		return err == nil && len(records) == 1
	}, 10*time.Second, 10*time.Millisecond, "the first shim never stored its line")

	second := exec.Command(shim, "--log-store", store, "--source", "s", "--", "echo", "second")
	var stderr bytes.Buffer
	second.Stderr = &stderr
	require.NoError(t, second.Start())
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.Wait() }()
	t.Cleanup(func() { _ = second.Process.Kill() })

	// The second shim's child finishes at once; the shim itself must
	// still be waiting on the store.
	select {
	case err := <-secondDone:
		t.Fatalf("the second shim exited (%v) while the first held the store; stderr: %s", err, stderr.String())
	case <-time.After(500 * time.Millisecond):
	}

	require.NoError(t, os.WriteFile(release, nil, 0o644))
	require.NoError(t, <-firstDone)
	select {
	case err := <-secondDone:
		require.NoError(t, err, "stderr: %s", stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the second shim did not finish after the first exited")
	}
	assert.Empty(t, stderr.String())

	records, _, err := logstore.Since(store, time.Time{}, nil)
	require.NoError(t, err)
	var msgs []string
	for _, r := range records {
		msgs = append(msgs, r.Msg)
	}
	assert.Equal(t, []string{"first", "second"}, msgs)
}

// TestShim_StoreOpenFailure: a store the shim cannot open is reported
// on its stderr, naming the store, and the child still runs to
// completion, its output drained though there is nowhere to put it.
// When the child exits the shim reports how many lines it dropped.
func TestShim_StoreOpenFailure(t *testing.T) {
	shim := buildShim(t)
	store := unopenableStore(t)
	marker := filepath.Join(t.TempDir(), "finished")

	// Far more output than a pipe holds, on both streams, so a shim that
	// stopped draining would leave the child blocked on a write.
	cmd := exec.Command(shim, "--log-store", store, "--source", "s", "--", "sh", "-c",
		"yes tick 2>/dev/null | head -n 200000; yes tock 2>/dev/null | head -n 200000 >&2; touch "+marker+"; exit 3")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	select {
	case err := <-done:
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, 3, exitErr.ExitCode(), "the child's exit code was not passed on")
	case <-time.After(20 * time.Second):
		t.Fatal("the child never finished: the shim stopped draining it")
	}
	_, err := os.Stat(marker)
	require.NoError(t, err, "the child did not run to completion")
	assert.Contains(t, stderr.String(), "devm-setsid-shim: open log store")
	assert.Contains(t, stderr.String(), store)
	assert.Contains(t, stderr.String(), "devm-setsid-shim: log store never opened; 400000 lines were dropped\n")
}

// TestShim_RetriesTheStoreUntilItOpens: a store that cannot be opened
// when the shim starts is tried again until it opens. Meanwhile the
// child's output is drained and dropped, so the child, writing far more
// than a pipe holds, never blocks; once the store opens its first record
// is a WARN counting the dropped lines, and the child's later lines
// follow it. The failure is reported once however many tries fail.
func TestShim_RetriesTheStoreUntilItOpens(t *testing.T) {
	shim := buildShimWith(t, "-X main.storeRetry=20ms")
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "parent")
	require.NoError(t, os.WriteFile(parent, nil, 0o644))
	store := filepath.Join(parent, "store")
	written := filepath.Join(tmp, "written")
	release := filepath.Join(tmp, "release")

	// yes inherits the shim's ignored SIGPIPE, so it reports the pipe
	// head closes; that report is not one of the lines counted here.
	const ticks = 200000
	cmd := exec.Command(shim, "--log-store", store, "--source", "s", "--project", "p", "--", "sh", "-c",
		fmt.Sprintf("yes tick 2>/dev/null | head -n %d; touch %s; while [ ! -e %s ]; do sleep 0.01; done; echo after-1; echo after-2 >&2", ticks, written, release))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	require.Eventually(t, func() bool {
		_, err := os.Stat(written)
		return err == nil
	}, 20*time.Second, 10*time.Millisecond, "the child blocked writing while the store could not be opened")
	// Let several tries fail before the store can open.
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, os.Remove(parent))
	require.NoError(t, os.Mkdir(parent, 0o700))
	require.Eventually(t, func() bool {
		records, _, err := logstore.Since(store, time.Time{}, nil)
		return err == nil && len(records) > 0
	}, 10*time.Second, 10*time.Millisecond, "the shim never opened the store")
	require.NoError(t, os.WriteFile(release, nil, 0o644))

	select {
	case err := <-done:
		require.NoError(t, err, "stderr: %s", stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the shim did not finish after its child")
	}

	records, _, err := logstore.Since(store, time.Time{}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, records)
	gap := records[0]
	assert.Equal(t, "WARN", gap.Level)
	assert.Equal(t, "s", gap.Source)
	assert.Equal(t, "p", gap.Project)
	require.IsType(t, json.Number(""), gap.Attrs["dropped"])
	n, err := gap.Attrs["dropped"].(json.Number).Int64()
	require.NoError(t, err)
	dropped := int(n)
	assert.Equal(t, fmt.Sprintf("log store open after %d lines were dropped", dropped), gap.Msg)
	assert.Positive(t, dropped)

	// Lines still in the pipe when the store opened are stored rather
	// than dropped; either way none goes missing.
	var stored int
	var rest []string
	for _, r := range records[1:] {
		assert.Equal(t, "INFO", r.Level)
		if r.Msg == "tick" {
			stored++
		} else {
			rest = append(rest, r.Msg)
		}
	}
	assert.Equal(t, ticks, dropped+stored)
	assert.ElementsMatch(t, []string{"after-1", "after-2"}, rest)

	assert.Equal(t, 1, strings.Count(stderr.String(), "devm-setsid-shim: open log store"), "stderr: %s", stderr.String())
	assert.Contains(t, stderr.String(), store)
	assert.Contains(t, stderr.String(), fmt.Sprintf("devm-setsid-shim: log store open after %d lines were dropped\n", dropped))
}

// TestShim_NoGapRecordWhenNothingWasDropped: a store that opens on a
// later try before the child has written anything holds only the
// child's lines, with no WARN record, since nothing was lost.
func TestShim_NoGapRecordWhenNothingWasDropped(t *testing.T) {
	shim := buildShimWith(t, "-X main.storeRetry=20ms")
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "parent")
	require.NoError(t, os.WriteFile(parent, nil, 0o644))
	store := filepath.Join(parent, "store")
	release := filepath.Join(tmp, "release")

	cmd := exec.Command(shim, "--log-store", store, "--source", "s", "--", "sh", "-c",
		"while [ ! -e "+release+" ]; do sleep 0.01; done; echo only")
	stderrPipe, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stderrPipe)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	nextLine := func() string {
		select {
		case l, ok := <-lines:
			require.True(t, ok, "the shim's stderr closed early")
			return l
		case <-time.After(10 * time.Second):
			t.Fatal("no line on the shim's stderr")
			return ""
		}
	}

	// Make the store openable only once the first open has failed.
	assert.Contains(t, nextLine(), "devm-setsid-shim: open log store")
	require.NoError(t, os.Remove(parent))
	require.NoError(t, os.Mkdir(parent, 0o700))
	assert.Equal(t, "devm-setsid-shim: log store open after 0 lines were dropped", nextLine())
	require.NoError(t, os.WriteFile(release, nil, 0o644))

	_, open := <-lines
	assert.False(t, open, "unexpected further stderr")
	require.NoError(t, cmd.Wait())
	records, _, err := logstore.Since(store, time.Time{}, nil)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, "INFO", records[0].Level)
	assert.Equal(t, "only", records[0].Msg)
}

// unopenableStore returns a store path the shim cannot create: its
// parent is a regular file.
func unopenableStore(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	return filepath.Join(file, "store")
}

// shimCmd is the shim running child, with a store in a temp dir.
func shimCmd(t *testing.T, shim string, child ...string) *exec.Cmd {
	t.Helper()
	store := filepath.Join(t.TempDir(), "store")
	return exec.Command(shim, append([]string{"--log-store", store, "--source", "test", "--"}, child...)...)
}

// readPID waits for path to hold a PID and returns it.
func readPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "no pid in %s", path)
	return pid
}

// findNamedChildOf returns the PID of a process whose command name is
// `name` and whose parent is `parentPID`. Returns 0 if none.
func findNamedChildOf(t *testing.T, parentPID int, name string) int {
	t.Helper()
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(parentPID), name).CombinedOutput()
	if err != nil {
		return 0
	}
	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(lines[0])
	require.NoError(t, err)
	return pid
}

// findSleepChildOf returns the PID of the direct child of parentPID.
// The shim performs exactly one fork + exec (of sleep), so filtering
// by PPID alone is unambiguous. Deliberately does NOT filter by comm:
// pgrep's comm filter matches on the child's post-exec name, but
// there is a brief fork→execve window where the child exists under
// parentPID with comm still "devm-setsid-shim" (or similar). Under
// `go test ./...` load that window has been observed to stretch past
// the test's poll budget, flaking the test. Matching by PPID alone
// catches the child the instant fork completes.
func findSleepChildOf(t *testing.T, parentPID int) int {
	t.Helper()
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(parentPID)).CombinedOutput()
	if err != nil {
		// pgrep returns exit 1 when no match; treat as zero rather than error
		return 0
	}
	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(lines[0])
	require.NoError(t, err)
	return pid
}

// buildShim compiles the shim into a temp dir and returns its path.
func buildShim(t *testing.T) string {
	t.Helper()
	return buildShimWith(t, "")
}

// buildShimWith is buildShim linked with ldflags.
func buildShimWith(t *testing.T, ldflags string) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "shim")
	build := exec.Command("go", "build", "-ldflags", ldflags, "-o", out, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build shim: %v\n%s", err, output)
	}
	return out
}
