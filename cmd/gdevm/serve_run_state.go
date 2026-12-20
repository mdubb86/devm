package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/procid"
)

// Rediscovery of orphaned runs after a `systemctl restart
// devm-serve.service`. The unit is KillMode=process so bash
// children survive the restart; without rediscovery those children
// would be invisible to the new devm serve — not listed by
// `devm runs`, not stoppable by `devm stop <name>`. Rediscovery
// scans per-run state files written at run start and re-registers
// the still-live ones as orphans in the registry.
//
// Orphans differ from first-party runs in one way: we are not their
// parent, so we cannot wait() for an exit code. Their `cmd` field
// is nil (the sentinel); death is detected by polling the process
// group (procid.SignalGroup with signal 0) and `exit_code` is recorded
// as -1 ("unknown").

// runStateVersion tags the on-disk schema. A file of an older version
// names its group but no identity for it: rediscovery stops that run,
// once it has confirmed the group is a devm run (stopOlderRun). A file
// of a newer version cannot be read and is removed.
const runStateVersion = 3

// orphanPollInterval is how often the orphan reaper tests whether a
// rediscovered process group is still alive. Package var so tests
// can shrink it.
var orphanPollInterval = 2 * time.Second

// runState is the on-disk shape persisted next to a run's log file so
// devm serve can rediscover an orphaned run after a daemon restart.
// Attached runs' state is written too: on restart the attached client
// is gone (EOF on the TCP pipe) but the bash child survives under
// KillMode=process, so from the new daemon's point of view it is an
// orphan just like a detached run.
type runState struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	// Leader is the group's leader as it started (its PID is the
	// group's ID), so a rediscovered group whose ID another process now
	// holds is not taken for this run's.
	Leader    procid.Process `json:"leader"`
	StartedAt time.Time      `json:"started_at"`
}

// olderRunState is what every older version of runState recorded:
// the run and its group's ID.
type olderRunState struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	Pgid    int    `json:"pgid"`
}

// stateFileForName is the on-disk path of a run's persisted state.
// Lives next to the log file so the two travel together on backup /
// cleanup.
func stateFileForName(name string) string {
	return filepath.Join(logsDir, name+".state")
}

// writeRunState atomically writes r's rediscovery state to
// <logsDir>/<name>.state. Called after cmd.Start, so pgid is known.
func writeRunState(r *run) error {
	s := runState{
		Version:   runStateVersion,
		Name:      r.name,
		Leader:    r.leader,
		StartedAt: r.startedAt,
	}
	body, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal run state: %w", err)
	}
	final := stateFileForName(r.name)
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("write run state: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename run state: %w", err)
	}
	return nil
}

// removeRunState deletes a run's persisted state file. Called from
// the reaper goroutine after bash exits and from the orphan poller
// when it observes the pgroup gone, so stale state files don't
// accumulate. Idempotent.
func removeRunState(name string) {
	_ = os.Remove(stateFileForName(name))
}

// rediscoverRuns scans logsDir for *.state files left by a previous
// devm serve. Each file that references a still-live process group
// becomes an orphan in reg; each file whose pgroup is gone, or whose
// contents are unparseable, is removed. Called once at serve startup
// before the HTTP listener accepts traffic.
//
// Errors are logged but never fatal — a single broken state file
// must not prevent serve from starting, since the operator's recovery
// path is `devm stop <name>` on surviving runs.
func rediscoverRuns(reg *runRegistry) {
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("rediscover: read %s: %v", logsDir, err)
		}
		return
	}
	olderFiles := map[string]olderFile{}
	defer stopOlderRuns(olderFiles)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if filepath.Ext(name) != ".state" {
			continue
		}
		path := filepath.Join(logsDir, name)
		body, err := os.ReadFile(path)
		if err != nil {
			log.Printf("rediscover: read %s: %v", path, err)
			continue
		}
		var older olderRunState
		if err := json.Unmarshal(body, &older); err != nil {
			log.Printf("rediscover: parse %s: %v (removing)", path, err)
			_ = os.Remove(path)
			continue
		}
		if older.Version < runStateVersion {
			olderFiles[path] = olderFile{state: older, body: body}
			continue
		}
		if older.Version > runStateVersion {
			log.Printf("rediscover: error: %s is version %d, newer than this devm's %d; run %q may still be running untracked (removing)", path, older.Version, runStateVersion, older.Name)
			_ = os.Remove(path)
			continue
		}
		var s runState
		if err := json.Unmarshal(body, &s); err != nil {
			log.Printf("rediscover: parse %s: %v (removing)", path, err)
			_ = os.Remove(path)
			continue
		}
		if s.Name == "" {
			log.Printf("rediscover: %s missing fields (removing)", path)
			_ = os.Remove(path)
			continue
		}
		// Signal 0 to the group asks only whether it still exists, and
		// is this run's: it survives the leader exiting while a child
		// it backgrounded still holds the group, and is gone once
		// another process holds the leader's PID.
		leader := s.Leader
		alive, err := signalGroup(leader, 0)
		if errors.Is(err, errProcReadTimedOut) {
			// The run may be live: register it all the same, so its name
			// stays taken and `devm runs` lists it; its poller keeps
			// checking.
			log.Printf("rediscover: error: run %q (pid %d): %v; registering it as live, %s kept", s.Name, leader.PID(), err, path)
		} else if err != nil || !alive {
			if err != nil {
				log.Printf("rediscover: pgroup %d for %q: %v, cleaning state", leader.PID(), s.Name, err)
			} else {
				log.Printf("rediscover: pgroup %d for %q is gone, cleaning state", leader.PID(), s.Name)
			}
			_ = os.Remove(path)
			continue
		}
		r := &run{
			name: s.Name,
			// cmd: nil is the orphan sentinel. Readers that would
			// reach for cmd.Process must branch on it being nil.
			cmd:       nil,
			leader:    leader,
			startedAt: s.StartedAt,
			// Attached is impossible after a daemon restart — the
			// TCP pipe is gone — so a rediscovered run is always
			// detached from the new daemon's perspective.
			detach:     true,
			logPath:    logFileForName(s.Name),
			exitDone:   make(chan struct{}),
			pollerDone: make(chan struct{}),
		}
		if _, ok := reg.startExclusive(s.Name, r); !ok {
			// Startup is single-threaded; collision would mean two
			// state files for one name, which shouldn't happen.
			log.Printf("rediscover: collision registering %q, skipping", s.Name)
			continue
		}
		log.Printf("rediscover: registered %q (pgid %d)", s.Name, leader.PID())
		go pollOrphanExit(r)
	}
}

// pollOrphanExit watches a rediscovered run's process group. We can't
// wait() for it (not our child), so we poll it (checkGroup) until it is
// gone; a poll stuck on /proc is waited on again at the next tick. Exit
// code is -1 ("unknown"), reflected in `devm runs` as `exit ?`.
func pollOrphanExit(r *run) {
	defer close(r.pollerDone)
	ticker := time.NewTicker(orphanPollInterval)
	defer ticker.Stop()
	for range ticker.C {
		alive, err := checkGroup(r.leader)
		if errors.Is(err, errProcReadTimedOut) {
			log.Printf("orphan %q: error: poll process group %d: %v; still polling", r.name, r.leader.PID(), err)
			continue
		}
		if err != nil {
			// The group may still exist; keep polling.
			log.Printf("orphan %q: poll process group %d: %v", r.name, r.leader.PID(), err)
			continue
		}
		if alive {
			continue
		}
		r.exitCode = -1
		// State-file cleanup BEFORE signaling exitDone so a waiter
		// that unblocks on exitDone never observes a still-present
		// state file — important for tests that restore logsDir after
		// exitDone fires.
		removeRunState(r.name)
		close(r.exitDone)
		return
	}
}

// isOrphan reports whether r was rediscovered (not spawned by this
// devm serve). The sentinel is cmd == nil.
func isOrphan(r *run) bool { return r.cmd == nil }

// procView is what rediscovery reads of the guest's /proc; tests
// replace guestProc, since darwin has no /proc.
type procView interface {
	// selfCgroup is devm serve's own cgroup: its unit's.
	selfCgroup() (string, error)
	// groupMembers lists the processes in process group pgid.
	groupMembers(pgid int) ([]int, error)
	// cgroup is pid's cgroup, or procid.ErrGone once pid has exited.
	cgroup(pid int) (string, error)
	// argv is pid's argv, or procid.ErrGone once pid has exited.
	argv(pid int) ([]string, error)
}

var guestProc procView = linuxProc{}

// olderRunStopGrace is how long stopping an older run waits after
// SIGTERM, and then after SIGKILL; tests shorten it.
var olderRunStopGrace = gracefulStopTimeout

// serveGroup is devm serve's own process group; tests point it at a
// child's, so a broken guard signals the child and not the test.
var serveGroup = syscall.Getpgrp

// procReadBound is how long devm serve waits on any one read of /proc.
// A process stuck in D state can block a read of its /proc files (its
// cmdline above all) for good. Tests shorten it.
var procReadBound = 2 * time.Second

// groupAlive asks whether leader's group still exists and is its run's
// (procid.SignalGroup with signal 0, which reads /proc); tests replace
// it with one that never returns.
var groupAlive = func(leader procid.Process) (bool, error) { return procid.SignalGroup(leader, 0) }

// killGroup sends sig to process group pgid; tests replace it to fail.
var killGroup = func(pgid int, sig syscall.Signal) error { return syscall.Kill(-pgid, sig) }

// errProcReadTimedOut is a read of /proc that outlived procReadBound.
var errProcReadTimedOut = errors.New("timed out")

// boundedProc bounds each of view's calls by procReadBound. A call that
// times out is left running, and ends whenever its read returns.
type boundedProc struct{ view procView }

// bounded runs read once, giving up after procReadBound. A read that
// times out is left running, and ends whenever it returns. It is for
// reads with one caller each: the older-run reads at startup and a
// start's leader lookup.
func bounded[T any](what string, read func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := read()
		ch <- result{v, err}
	}()
	bound := procReadBound
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(bound):
		var zero T
		return zero, fmt.Errorf("%s: %w after %s", what, errProcReadTimedOut, bound)
	}
}

// sharedReads runs at most one read per key at a time, and waits
// procReadBound for it. A caller that finds a read of its key in flight
// waits on that read, so a read stuck on /proc holds one goroutine
// however many callers time out on it.
type sharedReads[K comparable, T any] struct {
	mu      sync.Mutex
	pending map[K]*sharedRead[T]
}

// sharedRead is one read in flight; v and err are set before done
// closes.
type sharedRead[T any] struct {
	done chan struct{}
	v    T
	err  error
}

func (s *sharedReads[K, T]) get(key K, what string, read func() (T, error)) (T, error) {
	s.mu.Lock()
	f, ok := s.pending[key]
	if !ok {
		f = &sharedRead[T]{done: make(chan struct{})}
		if s.pending == nil {
			s.pending = map[K]*sharedRead[T]{}
		}
		s.pending[key] = f
		go func() {
			f.v, f.err = read()
			s.mu.Lock()
			delete(s.pending, key)
			s.mu.Unlock()
			close(f.done)
		}()
	}
	s.mu.Unlock()
	bound := procReadBound
	select {
	case <-f.done:
		return f.v, f.err
	case <-time.After(bound):
		var zero T
		return zero, fmt.Errorf("%s: %w after %s", what, errProcReadTimedOut, bound)
	}
}

// groupChecks are the checks of a run's group, one per leader: startup
// rediscovery, the orphan poller and stops all share it.
var groupChecks sharedReads[procid.Process, bool]

// checkGroup asks, bounded and shared, whether leader's group is still
// its run's.
func checkGroup(leader procid.Process) (bool, error) {
	alive := groupAlive
	return groupChecks.get(leader, fmt.Sprintf("check process group %d", leader.PID()), func() (bool, error) { return alive(leader) })
}

// signalGroup is procid.SignalGroup with its /proc read bounded: sig goes
// to leader's group only after a check that returned in time found it
// still the run's. A check that times out signals nothing, even once it
// returns. As in procid.SignalGroup, the check and the signal are two
// calls.
func signalGroup(leader procid.Process, sig syscall.Signal) (bool, error) {
	alive, err := checkGroup(leader)
	if err != nil || !alive || sig == 0 {
		return alive, err
	}
	if err := killGroup(leader.PID(), sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, fmt.Errorf("kill process group %d: %w", leader.PID(), err)
	}
	return true, nil
}

func (b boundedProc) selfCgroup() (string, error) {
	return bounded("read devm serve's own cgroup", b.view.selfCgroup)
}

func (b boundedProc) groupMembers(pgid int) ([]int, error) {
	return bounded(fmt.Sprintf("list the members of process group %d", pgid), func() ([]int, error) { return b.view.groupMembers(pgid) })
}

func (b boundedProc) cgroup(pid int) (string, error) {
	return bounded(fmt.Sprintf("read the cgroup of pid %d", pid), func() (string, error) { return b.view.cgroup(pid) })
}

func (b boundedProc) argv(pid int) ([]string, error) {
	return bounded(fmt.Sprintf("read the argv of pid %d", pid), func() ([]string, error) { return b.view.argv(pid) })
}

// serveUnit is the systemd unit devm serve runs as
// (internal/scripts/devm-serve.service, installed under that name).
const serveUnit = "devm-serve.service"

// formerServeUnit is the unit the daemon ran as under the guest binary's
// former name, gdevm. install.sh stops and removes it on upgrade, but its
// runs outlive it (KillMode=process) in its cgroup, beside serveUnit's.
const formerServeUnit = "gdevm-serve.service"

// runBashNames are the names ($0) a run's bash is started with: devm-run,
// and gdevm-run for runs the daemon started under the binary's former
// name.
var runBashNames = []string{"devm-run", "gdevm-run"}

// isRunBash reports whether argv is a bash devm serve starts for a run:
// bash -c <script> devm-run [args...].
func isRunBash(argv []string) bool {
	return len(argv) >= 4 && argv[0] == "bash" && argv[1] == "-c" && slices.Contains(runBashNames, argv[3])
}

// isRunBashFor reports whether argv is the bash devm serve starts for
// run name: one whose script ends in `name "$@"`.
func isRunBashFor(argv []string, name string) bool {
	return isRunBash(argv) && strings.HasSuffix(argv[2], "\n"+name+` "$@"`)
}

// checkServeCgroup refuses a cgroup that is not devm serve's unit: the
// older-run rule below means something only when devm serve runs under
// systemd as serveUnit.
func checkServeCgroup(cg string) error {
	if path.Base(cg) != serveUnit {
		return fmt.Errorf("devm serve runs in cgroup %q, not %s's", cg, serveUnit)
	}
	return nil
}

// runCgroups are the cgroups an older run's processes can be in: devm
// serve's own (self), and the former unit's beside it.
func runCgroups(self string) []string {
	return []string{self, path.Join(path.Dir(self), formerServeUnit)}
}

// stopOlderRuns handles the state files of older devm versions, which
// record a run's group but no identity for it. They are stopped
// together, and all are waited for before rediscovery returns, so no
// stop outlives it into serving; each stop is bounded by its own grace
// (at most twice olderRunStopGrace) and each of its /proc reads by
// procReadBound, so together they take no longer than the slowest one.
func stopOlderRuns(files map[string]olderFile) {
	if len(files) == 0 {
		return
	}
	var wg sync.WaitGroup
	for path, s := range files {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stopOlderRun(boundedProc{guestProc}, path, s)
		}()
	}
	wg.Wait()
}

// stopOlderRun handles the state file at path, written by an older
// devm. It never leaves the run untracked. Every run's processes stay
// in devm serve's cgroup across its restarts (KillMode=process), or, for
// runs the former unit started, in that unit's; nothing else runs in
// either (runCgroups), so:
//   - a group with a member in those cgroups is the run, and is stopped,
//     whether its leader has exited or exec'd into the run's program;
//   - unless its live leader is a run's bash for another run (that run
//     took the ID only after this group was gone), or the group is
//     devm serve's own (its ID taken by devm serve after a reboot):
//     then this run has ended;
//   - a group with no member there (none at all, or one of another
//     boot's processes holding the ID) has ended, and the file goes.
//
// Only a failed read of /proc is an error, and then the file stays for
// the next start. The file is removed only while it still holds what was
// read, so a newer run of the same name started meanwhile keeps its own.
func stopOlderRun(view procView, path string, f olderFile) {
	s := f.state
	if s.Name == "" || s.Pgid <= 0 {
		log.Printf("rediscover: error: %s (version %d) names no run and group; left in place", path, s.Version)
		return
	}
	self, err := view.selfCgroup()
	if err == nil {
		err = checkServeCgroup(self)
	}
	if err != nil {
		log.Printf("rediscover: error: run %q (pgroup %d), from a version %d state file: %v; it may still be running untracked; %s left in place", s.Name, s.Pgid, s.Version, err, path)
		return
	}
	members, err := runMembers(view, s.Pgid, runCgroups(self))
	if err != nil {
		log.Printf("rediscover: error: run %q (pgroup %d), from a version %d state file: %v; it may still be running untracked; %s left in place", s.Name, s.Pgid, s.Version, err, path)
		return
	}
	if len(members) == 0 {
		log.Printf("rediscover: run %q (pgroup %d), from a version %d state file, has ended: no process of that group is in %s's or %s's cgroup; removing %s", s.Name, s.Pgid, s.Version, serveUnit, formerServeUnit, path)
		removeIfUnchanged(path, f.body)
		return
	}
	if s.Pgid == serveGroup() {
		log.Printf("rediscover: run %q (pgroup %d), from a version %d state file, has ended: its group ID is now devm serve's own; removing %s", s.Name, s.Pgid, s.Version, path)
		removeIfUnchanged(path, f.body)
		return
	}
	if argv, err := view.argv(s.Pgid); err == nil && isRunBash(argv) && !isRunBashFor(argv, s.Name) {
		log.Printf("rediscover: run %q (pgroup %d), from a version %d state file, has ended: its group ID now belongs to another devm run (%q); removing %s", s.Name, s.Pgid, s.Version, argv, path)
		removeIfUnchanged(path, f.body)
		return
	} else if err != nil && !errors.Is(err, procid.ErrGone) {
		log.Printf("rediscover: error: run %q (pgroup %d), from a version %d state file: read its leader: %v; %s left in place", s.Name, s.Pgid, s.Version, err, path)
		return
	}
	log.Printf("rediscover: stopping run %q (pgroup %d), started by an older devm (state version %d)", s.Name, s.Pgid, s.Version)
	if err := stopRunGroup(view, s.Pgid, runCgroups(self), olderRunStopGrace); err != nil {
		log.Printf("rediscover: error: stop run %q (pgroup %d): %v; %s left in place", s.Name, s.Pgid, err, path)
		return
	}
	log.Printf("rediscover: stopped run %q (pgroup %d)", s.Name, s.Pgid)
	removeIfUnchanged(path, f.body)
}

// olderFile is an older-version state file as rediscovery read it.
type olderFile struct {
	state olderRunState
	body  []byte
}

// removeIfUnchanged removes the state file at path only while it still
// holds body. A run of the same name started meanwhile has written its
// own state there, which is kept.
func removeIfUnchanged(path string, body []byte) {
	now, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("rediscover: error: read %s before removing it: %v; left in place", path, err)
		}
		return
	}
	if !bytes.Equal(now, body) {
		log.Printf("rediscover: %s now holds a newer run's state; kept", path)
		return
	}
	_ = os.Remove(path)
}

// runMembers lists the members of group pgid that are in one of cgroups.
func runMembers(view procView, pgid int, cgroups []string) ([]int, error) {
	members, err := view.groupMembers(pgid)
	if err != nil {
		return nil, err
	}
	var in []int
	for _, pid := range members {
		cg, err := view.cgroup(pid)
		if errors.Is(err, procid.ErrGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if slices.Contains(cgroups, cg) {
			in = append(in, pid)
		}
	}
	return in, nil
}

// stopRunGroup stops group pgid, a run in cgroups: SIGTERM, then SIGKILL
// once grace runs out. Each signal goes to the group right after a read
// found a member of it in one of them. A group with a live member
// holds its ID, but the read and the signal are two steps: the group can
// end between them, and its ID be taken again before the signal. That
// needs Linux's cyclic PID counter to wrap in the gap, which nothing
// here comes near.
func stopRunGroup(view procView, pgid int, cgroups []string, grace time.Duration) error {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		members, err := runMembers(view, pgid, cgroups)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			return nil
		}
		if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("%s process group %d: %w", sig, pgid, err)
		}
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			members, err := runMembers(view, pgid, cgroups)
			if err != nil {
				return err
			}
			if len(members) == 0 {
				return nil
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return fmt.Errorf("process group %d survived SIGKILL", pgid)
}

// linuxProc reads the guest's /proc.
type linuxProc struct{}

func (linuxProc) selfCgroup() (string, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	return parseUnitCgroup(string(b))
}

func (linuxProc) groupMembers(pgid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a process directory
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if isGone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pgrp, err := parseStatPgrp(string(stat))
		if err != nil {
			return nil, fmt.Errorf("/proc/%d/stat: %w", pid, err)
		}
		if pgrp == pgid {
			members = append(members, pid)
		}
	}
	return members, nil
}

func (linuxProc) cgroup(pid int) (string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if isGone(err) {
		return "", procid.ErrGone
	}
	if err != nil {
		return "", err
	}
	return parseUnitCgroup(string(b))
}

func (linuxProc) argv(pid int) ([]string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if isGone(err) {
		return nil, procid.ErrGone
	}
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), nil
}

// isGone reports whether a /proc read failed because the process has
// exited: its directory is gone, or it was reaped mid-read (ESRCH).
func isGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// parseStatPgrp reads the process group (field 5) from the text of
// /proc/<pid>/stat, counting fields from the last ')' as the command
// name may hold spaces and ')'.
func parseStatPgrp(stat string) (int, error) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, fmt.Errorf("no ')' in %q", stat)
	}
	// After the command: state (3), ppid (4), pgrp (5).
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 3 {
		return 0, fmt.Errorf("%d fields after the command, want at least 3: %q", len(fields), stat)
	}
	return strconv.Atoi(fields[2])
}

// parseUnitCgroup reads the cgroup path systemd places a unit's
// processes in from the text of /proc/<pid>/cgroup: the cgroup v2 line
// (0::<path>), or under v1 the name=systemd hierarchy's. systemd's
// layout puts a system service in /system.slice/<unit>.
func parseUnitCgroup(text string) (string, error) {
	var v2 string
	for _, line := range strings.Split(text, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[1] == "name=systemd":
			return parts[2], nil
		case parts[0] == "0" && parts[1] == "":
			v2 = parts[2]
		}
	}
	if v2 == "" {
		return "", fmt.Errorf("no systemd or cgroup v2 line in %q", text)
	}
	return v2, nil
}
