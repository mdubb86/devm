package host

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

func TestParseOrphanSoftnets(t *testing.T) {
	binary := "/Users/michael/Library/Application Support/devm/softnet-bin/softnet"
	psOutput := `  100     1    01:02 /usr/sbin/syslogd
  200     1    00:07 ` + binary + ` --vm-fd 0 --vm-mac-address aa:bb:cc:dd:ee:01
  300 45000    00:07 ` + binary + ` --vm-fd 0 --vm-mac-address aa:bb:cc:dd:ee:02
  400     1    00:07 /opt/homebrew/bin/softnet --vm-fd 0 --vm-mac-address aa:bb:cc:dd:ee:03
  500     1 01:00:00 ` + binary + ` --version
  600     1    00:07 /usr/bin/grep ` + binary + `
`
	got, bad := parseOrphanSoftnets(psOutput, binary)
	assert.Empty(t, bad)
	assert.Equal(t, []listedSoftnet{{PID: 200, Elapsed: 7 * time.Second}, {PID: 500, Elapsed: time.Hour}}, got,
		"only PPID==1 lines whose command is the softnet binary; a live PPID, another binary, or a command that only names it are left alone")
}

// A line running the softnet binary that cannot be parsed is reported,
// naming it, and never stops the lines around it.
func TestParseOrphanSoftnets_ALineThatCannotBeParsedIsReported(t *testing.T) {
	binary := "/Users/michael/Library/Application Support/devm/softnet-bin/softnet"
	for name, line := range map[string]string{
		"pid":   "notanint 1 00:07 " + binary + " --vm-fd 0",
		"ppid":  "  700 x 00:07 " + binary + " --vm-fd 0",
		"etime": "  700 1 notatime " + binary + " --vm-fd 0",
		"short": "  700 1 " + binary + " --vm-fd 0",
	} {
		t.Run(name, func(t *testing.T) {
			got, bad := parseOrphanSoftnets("  200 1 00:07 "+binary+"\n"+line+"\n  300 1 00:08 "+binary+"\n", binary)
			require.Len(t, bad, 1)
			assert.Contains(t, bad[0].Error(), strings.TrimSpace(line))
			assert.Equal(t, []listedSoftnet{{PID: 200, Elapsed: 7 * time.Second}, {PID: 300, Elapsed: 8 * time.Second}}, got)
		})
	}
}

func TestParseOrphanSoftnets_EmptyInput(t *testing.T) {
	got, bad := parseOrphanSoftnets("", "/anywhere/softnet-bin/softnet")
	assert.Empty(t, got)
	assert.Empty(t, bad)
}

// The reap signals each orphan softnet only while it is the process ps
// listed: a PID now held by a process that started at another time is
// left alone.
func TestReapOrphanSoftnets_NeverSignalsAPIDAnotherProcessHolds(t *testing.T) {
	listedPID, listedDone := startReapedSleep(t)
	otherPID, otherDone := startReapedSleep(t)
	listedAt := time.Now()
	since := func(pid int) time.Duration {
		started, err := heldProcess(t, pid).StartedAt()
		require.NoError(t, err)
		return listedAt.Sub(started).Truncate(time.Second)
	}

	reapOrphanSoftnets([]listedSoftnet{
		{PID: listedPID, Elapsed: since(listedPID)},
		{PID: otherPID, Elapsed: since(otherPID) + time.Hour},
	}, listedAt, listedAt, 100*time.Millisecond, noControlSock, unixSocketHolders(context.Background()))

	select {
	case <-listedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the listed orphan softnet was not stopped")
	}
	select {
	case <-otherDone:
		t.Fatal("the reap signalled a process that only reused a listed PID")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestReapOrphanSoftnets_RunsInBackgroundWithoutBlocking covers the
// daemon-startup call site: on a normal dev machine with no orphaned
// softnets present, ReapOrphanSoftnets must return immediately (it shells
// out to `ps` and does its work in a background goroutine) rather than
// stalling RunService's startup path.
func TestReapOrphanSoftnets_RunsInBackgroundWithoutBlocking(t *testing.T) {
	// A temp HOME, so the background reap looks for softnets under no
	// real runtime dir and can never stop the user's own.
	t.Setenv("HOME", t.TempDir())
	done := make(chan struct{})
	go func() {
		ReapOrphanSoftnets(context.Background(), identity.Prod)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReapOrphanSoftnets must return immediately, not block on ps/kill")
	}
}

func noControlSock(int) (string, error) { return "", nil }

// startPerl runs a perl script that prints "ready" once set up, waits
// for that line, and returns its pid and a channel closed when it exits.
func startPerl(t *testing.T, script string, args ...string) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("perl", append([]string{"-e", script}, args...)...)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)
	return cmd.Process.Pid, done
}

// startTermIgnoringSleep starts a process that ignores SIGTERM, as a
// softnet wedged past its shutdown does, so the reap has to SIGKILL it.
func startTermIgnoringSleep(t *testing.T) (int, <-chan struct{}) {
	return startPerl(t, `$| = 1; $SIG{TERM} = "IGNORE"; print "ready\n"; sleep 300`)
}

// startUnlinkingOnTerm starts a stand-in for a softnet built before it
// checked its path on the way out: on SIGTERM it unlinks path and exits.
func startUnlinkingOnTerm(t *testing.T, path string) (int, <-chan struct{}) {
	return startPerl(t, `$| = 1; $SIG{TERM} = sub { unlink $ARGV[0]; exit 0 }; print "ready\n"; sleep 300`, path)
}

func sockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "reap-sock-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// leftSocket binds a unix socket and closes it without unlinking, as a
// SIGKILLed softnet leaves its control socket.
func leftSocket(t *testing.T) string {
	t.Helper()
	path := filepath.Join(sockDir(t), "ctl.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	require.NoError(t, ln.Close())
	return path
}

// rebind does what a new softnet for the project does to path: removes
// it and binds its own socket there, held open until the test ends.
func rebind(t *testing.T, path string) {
	t.Helper()
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	ln.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln.Close() })
}

func reapOne(t *testing.T, pid int, sock string, grace time.Duration) {
	t.Helper()
	listedAt := time.Now()
	started, err := heldProcess(t, pid).StartedAt()
	require.NoError(t, err)
	reapOrphanSoftnets([]listedSoftnet{{PID: pid, Elapsed: listedAt.Sub(started).Truncate(time.Second)}},
		listedAt, listedAt, grace, func(got int) (string, error) {
			require.Equal(t, pid, got)
			return sock, nil
		}, unixSocketHolders(context.Background()))
}

func requireExits(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the orphan softnet was not stopped")
	}
}

// A softnet the reap has to SIGKILL runs no cleanup, so the reap removes
// the control socket it served.
func TestReapOrphanSoftnets_RemovesTheSocketOfASoftnetItKilled(t *testing.T) {
	pid, done := startTermIgnoringSleep(t)
	sock := leftSocket(t)

	reapOne(t, pid, sock, 200*time.Millisecond)

	requireExits(t, done)
	_, err := os.Stat(sock)
	assert.True(t, os.IsNotExist(err), "the killed softnet's control socket is still there: %v", err)
}

// A softnet that exits on SIGTERM removes its own socket; the reap never
// touches it.
func TestReapOrphanSoftnets_LeavesTheSocketOfASoftnetThatExitedOnTerm(t *testing.T) {
	pid, done := startReapedSleep(t)
	sock := leftSocket(t)

	reapOne(t, pid, sock, 200*time.Millisecond)

	requireExits(t, done)
	_, err := os.Stat(sock)
	assert.NoError(t, err, "the reap removed a socket it did not have to")
}

// A new softnet binding the path while the reap waits out the grace
// keeps its socket.
func TestReapOrphanSoftnets_LeavesAControlSocketBoundDuringTheReap(t *testing.T) {
	pid, done := startTermIgnoringSleep(t)
	sock := leftSocket(t)
	rebound := make(chan struct{})
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.Remove(sock)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err == nil {
			ln.SetUnlinkOnClose(false)
			t.Cleanup(func() { _ = ln.Close() })
		}
		close(rebound)
	}()

	reapOne(t, pid, sock, 500*time.Millisecond)

	requireExits(t, done)
	<-rebound
	_, err := os.Stat(sock)
	assert.NoError(t, err, "the reap removed the socket a new softnet bound")
}

// The path was bound again before the reap: the orphan must not be
// asked to exit, since its exit would unlink the live socket.
func TestReapOrphanSoftnets_AnOrphanWhosePathIsBoundAgainIsKilledNotTermed(t *testing.T) {
	sock := filepath.Join(sockDir(t), "ctl.sock")
	pid, done := startUnlinkingOnTerm(t, sock)
	rebind(t, sock)

	reapOne(t, pid, sock, 200*time.Millisecond)

	requireExits(t, done)
	_, err := os.Stat(sock)
	assert.NoError(t, err, "the orphan's exit unlinked the live softnet's socket")
}

// The path was bound again before the reap and the orphan has to be
// killed: the reap leaves the live socket in place.
func TestReapOrphanSoftnets_KilledOrphanLeavesAPathBoundAgainBeforeTheReap(t *testing.T) {
	sock := filepath.Join(sockDir(t), "ctl.sock")
	pid, done := startTermIgnoringSleep(t)
	rebind(t, sock)

	reapOne(t, pid, sock, 200*time.Millisecond)

	requireExits(t, done)
	_, err := os.Stat(sock)
	assert.NoError(t, err, "the reap removed the live softnet's socket")
}

func TestUnixSocketHolders(t *testing.T) {
	holders := unixSocketHolders(context.Background())
	sock := leftSocket(t)
	got, err := holders(sock)
	require.NoError(t, err)
	assert.Empty(t, got)

	rebind(t, sock)
	got, err = holders(sock)
	require.NoError(t, err)
	assert.Contains(t, got, os.Getpid())
}

func TestParseSoftnetControlSock(t *testing.T) {
	dir := "/tmp/devm-e2e-softnet-501"
	out := "p26393\nf4\nn->0xf866d224b3231b28\nf7\nn" + dir + "/e859d9c9c817fa994a05.sock\nf8\nn/tmp/devm-softnet-501/other.sock\n"
	got, err := parseSoftnetControlSock(out, dir)
	require.NoError(t, err)
	assert.Equal(t, dir+"/e859d9c9c817fa994a05.sock", got)

	got, err = parseSoftnetControlSock("p1\nf4\nn->0x1\n", dir)
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = parseSoftnetControlSock("p1\nn"+dir+"/a.sock\nn"+dir+"/b.sock\n", dir)
	assert.Error(t, err)
}
