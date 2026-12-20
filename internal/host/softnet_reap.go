package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/procid"
)

// orphanSoftnetKillGrace bounds how long ReapOrphanSoftnets waits after
// SIGTERM before escalating a surviving orphan to SIGKILL.
const orphanSoftnetKillGrace = 2 * time.Second

// ReapOrphanSoftnets kills every softnet process (see ensureSoftnetSymlink)
// whose parent has already exited — PPID == 1, reparented to launchd/init.
//
// softnet is a child `tart run --net-softnet` forks internally, not a
// process the supervisor tracks directly (see shutdownSoftnet in vm.go);
// stopVM now asks it to exit over its control socket, and softnet's own
// shutdown handling reliably unblocks and exits (internal/softnet/softnet.go,
// acceptUntilShutdown). But that only covers a clean stopVM. A daemon
// that's killed or crashes mid-project — before it reaches that code, or
// before this daemon instance even existed — leaves softnet running with
// nothing left to ask it to stop, and no supervisor record of it either.
//
// PPID == 1 is a safe, sufficient signal that a softnet is orphaned: a
// softnet still serving a live VM always has a live `tart run` parent
// (its own process, running for as long as the VM is up), so this never
// touches one that's still in use — it only ever kills processes whose
// owning `tart run` has already exited out from under them, which is
// exactly the leak this reaps.
//
// Each orphan is signalled only while it is the process ps listed
// (procid), so a softnet that exits on its own during the reap never
// has its PID's next holder stopped in its place.
//
// Runs in the background (non-blocking): daemon startup must not stall on
// `ps` or on waiting out the SIGKILL escalation grace window.
func ReapOrphanSoftnets(ctx context.Context, cfg identity.Config) {
	binary := filepath.Join(cfg.RuntimeDir(), "softnet-bin", "softnet")
	go func() {
		before := time.Now()
		out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,etime=,command=").Output()
		if err != nil {
			daemonlog.Errorf(ctx, "host: reap orphan softnets: ps: %v", err)
			return
		}
		after := time.Now()
		listed, bad := parseOrphanSoftnets(string(out), binary)
		for _, err := range bad {
			daemonlog.Errorf(ctx, "host: reap orphan softnets: %v; not reaped", err)
		}
		reapOrphanSoftnets(listed, before, after, orphanSoftnetKillGrace, softnetControlSockOf(ctx, SoftnetSockDir(cfg)), unixSocketHolders(ctx))
	}()
}

// softnetControlSockOf returns a lookup of the control socket a running
// softnet serves: the unix socket it has bound under dir, read from its
// open files. "" means it serves none.
func softnetControlSockOf(ctx context.Context, dir string) func(pid int) (string, error) {
	return func(pid int) (string, error) {
		out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-U", "-Fn").Output()
		var exit *exec.ExitError
		// lsof exits 1, printing nothing, when the process has no unix
		// socket open.
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("lsof pid %d: %w", pid, err)
		}
		return parseSoftnetControlSock(string(out), dir)
	}
}

// unixSocketHolders returns a lookup of the processes holding the unix
// socket bound at a path (none once nothing has it open).
func unixSocketHolders(ctx context.Context) func(path string) ([]int, error) {
	return func(path string) ([]int, error) {
		out, err := exec.CommandContext(ctx, "lsof", "-t", path).Output()
		var exit *exec.ExitError
		// lsof exits 1, printing nothing, when no process has it open.
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("lsof %s: %w", path, err)
		}
		var pids []int
		for _, f := range strings.Fields(string(out)) {
			pid, err := strconv.Atoi(f)
			if err != nil {
				return nil, fmt.Errorf("lsof %s: pid %q: %w", path, f, err)
			}
			pids = append(pids, pid)
		}
		return pids, nil
	}
}

// parseSoftnetControlSock picks, from `lsof -Fn` output for one process,
// the unix socket path under dir: "" when there is none, an error when
// there is more than one.
func parseSoftnetControlSock(lsofOutput, dir string) (string, error) {
	var found []string
	for _, line := range strings.Split(lsofOutput, "\n") {
		if name, ok := strings.CutPrefix(line, "n"); ok && strings.HasPrefix(name, dir+"/") {
			found = append(found, name)
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("more than one control socket under %s: %v", dir, found)
}

// listedSoftnet is one orphan softnet line of `ps` output.
type listedSoftnet struct {
	PID int
	// Elapsed is how long the process had been running when ps listed
	// it.
	Elapsed time.Duration
}

// reapOrphanSoftnets sends each listed orphan (listed by a ps that ran
// between before and after) SIGTERM, then, after grace, SIGKILL to each
// one that is still the process ps listed.
//
// An orphan's control socket path may already be bound again by a new
// softnet for the project (it removes the path and binds its own). An
// orphan whose path another process holds is sent SIGKILL at once: on
// SIGTERM a softnet unlinks its path on the way out (one built before
// it checked the path was still its own always does), which would take
// the live softnet's socket. A softnet that exits on SIGTERM removes its
// own socket; one that has to be killed cannot, so once it is gone the
// reap removes the path, unless some process holds it by then.
func reapOrphanSoftnets(listed []listedSoftnet, before, after time.Time, grace time.Duration, controlSock func(pid int) (string, error), holders func(path string) ([]int, error)) {
	var term, kill []orphanSoftnet
	for _, l := range listed {
		p, err := procid.LookupListed(l.PID, l.Elapsed, before, after)
		if errors.Is(err, procid.ErrGone) {
			daemonlog.Infof(context.Background(), "host: reap orphan softnets: %v; nothing to reap", err)
			continue
		}
		if err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnets: look up pid %d: %v; not reaped", l.PID, err)
			continue
		}
		o := orphanSoftnet{proc: p}
		if o.sock, err = controlSock(p.PID()); err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: find its control socket: %v; SIGKILL, so its exit cannot unlink a socket it does not own", p.PID(), err)
			kill = append(kill, o)
			continue
		}
		if o.sock == "" {
			term = append(term, o)
			continue
		}
		hs, err := holders(o.sock)
		if err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: who holds %s: %v; SIGKILL, so its exit cannot unlink a socket it does not own; the path stays", p.PID(), o.sock, err)
			o.sock = ""
			kill = append(kill, o)
			continue
		}
		if other := otherThan(hs, p.PID()); other != 0 {
			daemonlog.Infof(context.Background(), "host: reap orphan softnet pid %d: %s is bound again by pid %d; SIGKILL, so its exit cannot unlink that socket", p.PID(), o.sock, other)
			o.sock = ""
			kill = append(kill, o)
			continue
		}
		term = append(term, o)
	}
	if len(term)+len(kill) == 0 {
		return
	}
	var pids []int
	for _, o := range append(append([]orphanSoftnet{}, term...), kill...) {
		pids = append(pids, o.proc.PID())
	}
	daemonlog.Errorf(context.Background(), "host: reaping %d orphan softnet process(es) (parent already exited): %v", len(pids), pids)
	for _, o := range kill {
		if _, err := o.proc.Signal(syscall.SIGKILL); err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: %v", o.proc.PID(), err)
		}
	}
	if len(term) == 0 {
		return
	}
	for _, o := range term {
		if _, err := o.proc.Signal(syscall.SIGTERM); err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: %v", o.proc.PID(), err)
		}
	}
	time.Sleep(grace)
	for _, o := range term {
		killed, err := o.proc.Signal(syscall.SIGKILL)
		if err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: %v", o.proc.PID(), err)
			continue
		}
		if killed && o.sock != "" {
			removeKilledSoftnetSock(o, holders)
		}
	}
}

// otherThan returns the first of pids that is not pid, or 0.
func otherThan(pids []int, pid int) int {
	for _, p := range pids {
		if p != pid {
			return p
		}
	}
	return 0
}

// orphanSoftnet is one orphan softnet being reaped, with the control
// socket path it served ("" for none, or one it must not remove).
type orphanSoftnet struct {
	proc procid.Process
	sock string
}

// orphanSoftnetExitWait bounds how long the reap waits for a softnet it
// sent SIGKILL to before it removes its control socket.
const orphanSoftnetExitWait = 5 * time.Second

// removeKilledSoftnetSock removes the control socket of an orphan the
// reap had to SIGKILL, once it is gone, and only while no process holds
// the path: the orphan is dead, so a holder is a new softnet that bound
// it since. The check and the unlink are two calls; a new softnet
// binding the path between them is the one case this cannot rule out.
func removeKilledSoftnetSock(o orphanSoftnet, holders func(path string) ([]int, error)) {
	pid := o.proc.PID()
	deadline := time.Now().Add(orphanSoftnetExitWait)
	for {
		running, err := o.proc.Running()
		if err != nil {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: check it exited: %v; its control socket %s stays", pid, err, o.sock)
			return
		}
		if !running {
			break
		}
		if time.Now().After(deadline) {
			daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: still running %s after SIGKILL; its control socket %s stays", pid, orphanSoftnetExitWait, o.sock)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	hs, err := holders(o.sock)
	if err != nil {
		daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: who holds %s: %v; it stays", pid, o.sock, err)
		return
	}
	if len(hs) > 0 {
		daemonlog.Infof(context.Background(), "host: reap orphan softnet pid %d: %s is bound again by pid %d; left to it", pid, o.sock, hs[0])
		return
	}
	if err := os.Remove(o.sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		daemonlog.Errorf(context.Background(), "host: reap orphan softnet pid %d: remove its control socket %s: %v", pid, o.sock, err)
		return
	}
	daemonlog.Infof(context.Background(), "host: removed control socket %s of orphan softnet pid %d, which needed SIGKILL", o.sock, pid)
}

// parseOrphanSoftnets extracts orphaned softnets from `ps -axo
// pid=,ppid=,etime=,command=` output: every line whose command is
// softnetBinary and whose ppid is 1. A line running softnetBinary that
// does not parse is returned as an error naming it, and never stops the
// other lines from being returned. Split out from ReapOrphanSoftnets so
// tests don't have to shell out or spawn real processes.
func parseOrphanSoftnets(psOutput, softnetBinary string) ([]listedSoftnet, []error) {
	var out []listedSoftnet
	var bad []error
	for _, line := range strings.Split(psOutput, "\n") {
		at := strings.Index(line, softnetBinary)
		if at < 0 {
			continue
		}
		// The binary's path may hold spaces, so the fields before it
		// are found by its position: pid, ppid and etime, then the
		// command. More fields than that means another command that
		// only names the binary in its arguments.
		fields := strings.Fields(line[:at])
		if len(fields) > 3 {
			continue
		}
		if len(fields) < 3 {
			bad = append(bad, fmt.Errorf("ps line %q: want pid, ppid and etime before the command", line))
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			bad = append(bad, fmt.Errorf("ps line %q: pid: %w", line, err))
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			bad = append(bad, fmt.Errorf("ps line %q: ppid: %w", line, err))
			continue
		}
		elapsed, err := parseEtime(fields[2])
		if err != nil {
			bad = append(bad, fmt.Errorf("ps line %q: %w", line, err))
			continue
		}
		if ppid != 1 {
			continue // still owned by a live tart-run — never touch this one
		}
		out = append(out, listedSoftnet{PID: pid, Elapsed: elapsed})
	}
	return out, bad
}
