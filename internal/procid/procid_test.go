package procid

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// standIn starts a sleep the test reaps as soon as it exits, and returns
// it with a channel closed then.
func standIn(t *testing.T, cmd *exec.Cmd) (Process, <-chan struct{}) {
	t.Helper()
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	p, err := Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	return p, exited
}

func assertAlive(t *testing.T, exited <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-exited:
		t.Fatal(msg)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestLookup_AFreePIDIsErrGone(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	_, err := Lookup(cmd.Process.Pid)
	assert.ErrorIs(t, err, ErrGone)
}

// A PID held by a process that started at another time is not the
// process recorded for it: Signal sends nothing to it.
func TestSignal_NeverSignalsAPIDAnotherProcessHolds(t *testing.T) {
	holder, exited := standIn(t, exec.Command("sleep", "30"))
	earlier := holder.Predecessor()
	sent, err := earlier.Signal(syscall.SIGTERM)
	require.NoError(t, err)
	assert.False(t, sent)
	assertAlive(t, exited, "Signal reached a process that only reused the PID")

	sent, err = holder.Signal(syscall.SIGTERM)
	require.NoError(t, err)
	assert.True(t, sent)
}

// A group whose leader's PID another process holds is gone: SignalGroup
// sends nothing to the group of that PID.
func TestSignalGroup_NeverSignalsTheGroupOfAPIDAnotherProcessHolds(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	holder, exited := standIn(t, cmd)
	earlier := holder.Predecessor()
	sent, err := SignalGroup(earlier, syscall.SIGTERM)
	require.NoError(t, err)
	assert.False(t, sent)
	assertAlive(t, exited, "SignalGroup reached a group whose leader only reused the PID")

	sent, err = SignalGroup(holder, syscall.SIGTERM)
	require.NoError(t, err)
	assert.True(t, sent)
}

// A group outlives its leader while a member remains: with the leader's
// PID free, the group is still signalled.
func TestSignalGroup_SignalsAGroupWhoseLeaderHasExited(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & echo $!; exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	leader, err := Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	var member int
	_, err = fmt.Fscan(out, &member)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(member, syscall.SIGKILL) })
	_ = cmd.Wait() // the leader exits and is reaped

	sent, err := SignalGroup(leader, syscall.SIGKILL)
	require.NoError(t, err)
	assert.True(t, sent, "the group's surviving member was not signalled")
}

func TestLookupListed(t *testing.T) {
	holder, _ := standIn(t, exec.Command("sleep", "30"))
	started, err := holder.StartedAt()
	require.NoError(t, err)
	now := time.Now()
	elapsed := now.Sub(started).Truncate(time.Second)

	got, err := LookupListed(holder.PID(), elapsed, now, now)
	require.NoError(t, err)
	assert.Equal(t, holder, got)
	_, err = LookupListed(holder.PID(), elapsed+time.Hour, now, now)
	assert.ErrorIs(t, err, ErrGone)
}

// A ps that takes seconds to run still matches its own lines: the
// start a line implies is bounded by when ps started and when it
// returned, not by a fixed slack.
func TestLookupListed_APsThatTakesSecondsStillMatches(t *testing.T) {
	// launchd (or init): a process older than the window, so its etime
	// as of the window's start is well defined.
	holder, err := Lookup(1)
	require.NoError(t, err)
	started, err := holder.StartedAt()
	require.NoError(t, err)
	after := time.Now()
	before := after.Add(-3 * time.Second)
	// ps read its clock as it started, so etime was taken at before.
	elapsed := before.Sub(started).Truncate(time.Second)
	got, err := LookupListed(holder.PID(), elapsed, before, after)
	require.NoError(t, err)
	assert.Equal(t, holder, got)
}

func TestParseStatStartTicks(t *testing.T) {
	// A command name with a space and a ')' in it.
	stat := "4242 (a b) c) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 98765 1000000 200 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0\n"
	got, err := parseStatStartTicks(stat)
	require.NoError(t, err)
	assert.Equal(t, uint64(98765), got)
	_, err = parseStatStartTicks("4242 (x) S 1 2")
	assert.Error(t, err)
}

func TestParseBootTime(t *testing.T) {
	got, err := parseBootTime("cpu  1 2 3\nbtime 1700000000\nprocesses 9\n")
	require.NoError(t, err)
	assert.Equal(t, time.Unix(1700000000, 0), got)
	_, err = parseBootTime("cpu 1\n")
	assert.Error(t, err)
}

// No Process carries PID 0 or a negative PID, which kill(2) would take
// as a process group: the zero Process signals nothing.
func TestTheZeroProcessSignalsNothing(t *testing.T) {
	_, err := Lookup(0)
	assert.Error(t, err)
	sent, err := Process{}.Signal(syscall.SIGTERM)
	assert.Error(t, err)
	assert.False(t, sent)
	sent, err = SignalGroup(Process{}, syscall.SIGTERM)
	assert.Error(t, err)
	assert.False(t, sent)
}

// fakeProc serves the /proc files Linux's lookup reads.
type fakeProc map[string]string

func (f fakeProc) read(name string) ([]byte, error) {
	if v, ok := f[name]; ok {
		return []byte(v), nil
	}
	return nil, os.ErrNotExist
}

const fakeStat = "4242 (bash) S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 98765 1000000 200 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0\n"

// On Linux a process's identity is its start ticks and the boot's id,
// never a wall time: a step of the guest's clock (which moves btime)
// leaves it unchanged, and another boot changes it.
func TestProcStartMark_SurvivesAClockStepNotAReboot(t *testing.T) {
	proc := fakeProc{
		"/proc/4242/stat":                 fakeStat,
		"/proc/sys/kernel/random/boot_id": "boot-a\n",
		"/proc/stat":                      "cpu 1\nbtime 1700000000\n",
	}
	before, err := procStartMark(4242, proc.read)
	require.NoError(t, err)

	proc["/proc/stat"] = "cpu 1\nbtime 1700003600\n" // the clock stepped an hour
	after, err := procStartMark(4242, proc.read)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a clock step changed the process's identity")

	proc["/proc/sys/kernel/random/boot_id"] = "boot-b\n"
	rebooted, err := procStartMark(4242, proc.read)
	require.NoError(t, err)
	assert.NotEqual(t, before, rebooted, "the same ticks in another boot are another process")
}

// A task reaped between the open and the read of its stat (ESRCH), or
// with no /proc entry, is gone, not a failed lookup.
func TestProcStartMark_AReapedTaskIsErrGone(t *testing.T) {
	_, err := procStartMark(4242, fakeProc{}.read)
	assert.ErrorIs(t, err, ErrGone)
	_, err = procStartMark(4242, func(string) ([]byte, error) { return nil, syscall.ESRCH })
	assert.ErrorIs(t, err, ErrGone)
}

// The wall start of a Linux mark is btime plus its ticks, and exists
// only within its own boot.
func TestProcWallStart(t *testing.T) {
	proc := fakeProc{
		"/proc/sys/kernel/random/boot_id": "boot-a\n",
		"/proc/stat":                      "cpu 1\nbtime 1700000000\n",
	}
	got, err := procWallStart(mark{ticks: 150, boot: "boot-a"}, proc.read)
	require.NoError(t, err)
	assert.Equal(t, time.Unix(1700000000, 0).Add(1500*time.Millisecond), got)
	_, err = procWallStart(mark{ticks: 150, boot: "boot-b"}, proc.read)
	assert.Error(t, err)
}

// A Process round-trips through its persisted form, and reads back as
// the same identity.
func TestProcess_TextRoundTrip(t *testing.T) {
	holder, _ := standIn(t, exec.Command("sleep", "30"))
	text, err := holder.MarshalText()
	require.NoError(t, err)
	var back Process
	require.NoError(t, back.UnmarshalText(text))
	assert.Equal(t, holder, back)
	alive, err := back.Running()
	require.NoError(t, err)
	assert.True(t, alive)

	for _, bad := range []string{"", "1:2", "0:2:b", "x:2:b", "1:x:b"} {
		assert.Error(t, (&Process{}).UnmarshalText([]byte(bad)), bad)
	}
	_, err = Process{}.MarshalText()
	assert.Error(t, err)
}
