package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/procid"
)

// newOrphanTestEnv sets up globals so orphan rediscovery can be
// exercised safely under `go test -race`:
//
//   - logsDir → a per-test temp dir, so writes don't touch
//     production /var/log/devm;
//   - orphanPollInterval → 20ms, so the poller's death detection
//     lands inside a test deadline.
//
// Returns a fresh registry. The helper registers t.Cleanup that waits
// for every pollerDone / reaperDone in the registry to close BEFORE
// restoring the globals — those goroutines read logsDir and
// orphanPollInterval via removeRunState and the ticker respectively,
// so restoring first would race. t.Cleanup runs after the test
// body's defers, so tests use `defer kill()` on their spawned
// pgroups; by the time the drain runs, the pgroups are gone, the
// pollers have seen ESRCH, and the drain is a no-op.
func newOrphanTestEnv(t *testing.T) *runRegistry {
	t.Helper()
	base := t.TempDir()
	origLogsDir := logsDir
	logsDir = filepath.Join(base, "logs")
	origPoll := orphanPollInterval
	orphanPollInterval = 20 * time.Millisecond
	reg := newRunRegistry()
	t.Cleanup(func() {
		for _, r := range reg.list() {
			if r.pollerDone != nil {
				<-r.pollerDone
			}
			if r.reaperDone != nil {
				<-r.reaperDone
			}
			if r.outputDone != nil {
				<-r.outputDone
			}
		}
		logsDir = origLogsDir
		orphanPollInterval = origPoll
	})
	return reg
}

// spawnPgroupChild starts a long-lived child in its own process group
// via setpgid + /bin/sleep, mimicking what the real serve_run path
// produces. Returns pgid (= child pid, since it is its own pgroup
// leader) and a cleanup that SIGKILLs the pgroup on test end.
//
// The reaper goroutine mirrors what PID 1 (init/systemd) does for a
// real orphaned bash in prod: pick up SIGCHLD and wait() immediately.
// Without it the test's child becomes a zombie after SIGTERM, and
// Kill(-pgid, 0) keeps returning nil while the zombie sits in the
// proc table — pollOrphanExit never sees ESRCH and stopRun blocks
// forever on exitDone.
func spawnPgroupChild(t *testing.T, seconds int) (pgid int, cleanup func()) {
	t.Helper()
	cmd := exec.Command("/bin/sleep", fmt.Sprintf("%d", seconds))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	pgid = cmd.Process.Pid
	waited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waited)
	}()
	cleanup = func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-waited
	}
	return pgid, cleanup
}

// writeTestState writes a state file for `name` at the current
// logsDir (which the caller must have already pointed at a temp dir),
// for the group whose leader holds pgid now.
func writeTestState(t *testing.T, name string, pgid int) {
	t.Helper()
	leader, err := procid.Lookup(pgid)
	require.NoError(t, err)
	writeTestStateLeader(t, name, leader)
}

// writeTestStateLeader is writeTestState with the leader's identity
// given.
func writeTestStateLeader(t *testing.T, name string, leader procid.Process) {
	t.Helper()
	require.NoError(t, os.MkdirAll(logsDir, 0o755))
	body, err := json.Marshal(runState{
		Version:   runStateVersion,
		Name:      name,
		Leader:    leader,
		StartedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(stateFileForName(name), body, 0o644))
}

// TestRediscover_LivePgidRegisters: a state file pointing at a live
// pgroup produces an orphan row in the registry, with cmd=nil and the
// pgid preserved.
func TestRediscover_LivePgidRegisters(t *testing.T) {
	reg := newOrphanTestEnv(t)

	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()

	writeTestState(t, "livesleeper", pgid)

	rediscoverRuns(reg)

	r := reg.lookup("livesleeper")
	require.NotNil(t, r, "live pgid should have produced a registry row")
	assert.True(t, isOrphan(r), "rediscovered row must be an orphan (cmd=nil)")
	assert.Equal(t, pgid, r.leader.PID())
	assert.True(t, r.detach, "orphans are detached by construction")
	select {
	case <-r.exitDone:
		t.Fatal("exitDone should still be open — the pgroup is alive")
	default:
	}
}

// TestRediscover_DeadPgidCleansState: a state file whose pgid is
// already gone leaves nothing in the registry and removes the file.
func TestRediscover_DeadPgidCleansState(t *testing.T) {
	reg := newOrphanTestEnv(t)

	// Spawn and reap a child so we have a pgid that is guaranteed to
	// have existed and now be gone (safer than picking a random int
	// that might collide with an unrelated live process). true(1) is
	// at /bin/true on linux and /usr/bin/true on macOS — resolve via
	// PATH to avoid hardcoding either.
	truePath, err := exec.LookPath("true")
	require.NoError(t, err)
	cmd := exec.Command(truePath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	leader, err := procid.Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())

	writeTestStateLeader(t, "ghost", leader)

	rediscoverRuns(reg)

	assert.Nil(t, reg.lookup("ghost"))
	_, statErr := os.Stat(stateFileForName("ghost"))
	assert.True(t, os.IsNotExist(statErr), "dead state file should be removed")
}

// TestRediscover_InvalidJSONRemovesFile: a corrupted state file is
// removed (otherwise it would fail every rediscovery pass forever).
func TestRediscover_InvalidJSONRemovesFile(t *testing.T) {
	reg := newOrphanTestEnv(t)

	require.NoError(t, os.MkdirAll(logsDir, 0o755))
	require.NoError(t, os.WriteFile(stateFileForName("broken"), []byte("not json {{"), 0o644))

	rediscoverRuns(reg)

	assert.Nil(t, reg.lookup("broken"))
	_, err := os.Stat(stateFileForName("broken"))
	assert.True(t, os.IsNotExist(err), "broken state file should be removed")
}

// TestRediscover_VersionMismatchRemovesFile: a schema bump is signaled
// by the file being removed — operators lose rediscovery for runs
// started before the bump, which is explicit and self-healing on the
// next run.
func TestRediscover_VersionMismatchRemovesFile(t *testing.T) {
	reg := newOrphanTestEnv(t)

	require.NoError(t, os.MkdirAll(logsDir, 0o755))
	body, _ := json.Marshal(map[string]any{
		"version":    9999,
		"name":       "future",
		"pgid":       os.Getpid(),
		"started_at": time.Now().UTC(),
	})
	require.NoError(t, os.WriteFile(stateFileForName("future"), body, 0o644))

	rediscoverRuns(reg)

	assert.Nil(t, reg.lookup("future"))
	_, err := os.Stat(stateFileForName("future"))
	assert.True(t, os.IsNotExist(err))
}

// TestRediscover_StopKillsOrphan: a rediscovered orphan can be
// stopped via /v1/stop; stopRun terminates the pgroup and the poller
// signals exitDone within orphanPollInterval.
func TestRediscover_StopKillsOrphan(t *testing.T) {
	reg := newOrphanTestEnv(t)

	pgid, kill := spawnPgroupChild(t, 30)
	defer kill() // belt-and-suspenders if the test fails before stop

	writeTestState(t, "stoppable", pgid)

	rediscoverRuns(reg)
	require.NotNil(t, reg.lookup("stoppable"))

	// Mount the stop handler and fire.
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/stop?name=stoppable", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Process gone — Kill(pgid, 0) returns ESRCH.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pgid, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pgid %d still alive after /v1/stop + grace", pgid)
}

// TestRediscover_PollerMarksExitedOnExternalDeath: killing the
// pgroup out-of-band (not via /v1/stop) is detected by pollOrphanExit
// within one orphanPollInterval tick and exitDone is signaled.
func TestRediscover_PollerMarksExitedOnExternalDeath(t *testing.T) {
	reg := newOrphanTestEnv(t)

	pgid, kill := spawnPgroupChild(t, 30)
	writeTestState(t, "external", pgid)

	rediscoverRuns(reg)
	r := reg.lookup("external")
	require.NotNil(t, r)

	// Kill the pgroup externally — the poller's next tick should see
	// ESRCH and close exitDone.
	kill()

	select {
	case <-r.exitDone:
		assert.Equal(t, -1, r.exitCode, "orphan exit code is unknown and recorded as -1")
	case <-time.After(2 * time.Second):
		t.Fatal("exitDone not signaled within 2s of external kill")
	}
	// Poller also cleans up the state file on exit.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stateFileForName("external")); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("state file still present after orphan exit")
}

// TestRunStart_WritesStateFile: a /v1/run POST creates a state file
// with the live pgid, proving the rediscovery path has what it needs.
func TestRunStart_WritesStateFile(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "sleep_long", Detach: true})
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var r runResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&r))
	defer func() { _, _ = http.Post(serverURL+"/v1/stop?name=sleep_long", "", nil) }()

	body, err := os.ReadFile(stateFileForName("sleep_long"))
	require.NoError(t, err, "state file must exist after successful /v1/run")
	var s runState
	require.NoError(t, json.Unmarshal(body, &s))
	assert.Equal(t, runStateVersion, s.Version)
	assert.Equal(t, "sleep_long", s.Name)
	assert.Equal(t, r.Pid, s.Leader.PID(), "the group's leader must be recorded")
	alive, err := s.Leader.Running()
	require.NoError(t, err)
	assert.True(t, alive, "the recorded leader identity must be the live bash")
}

// TestRunExit_RemovesStateFile: after a short-lived run completes,
// the reaper goroutine removes the state file so it doesn't haunt
// the next rediscovery pass.
func TestRunExit_RemovesStateFile(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi", Args: []string{"world"}})
	_, _, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	resp.Body.Close()

	// Reaper runs concurrently; give it a brief window to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stateFileForName("say_hi")); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("state file not removed after run exit")
}

// TestListRuns_MarksOrphanAndExitUnknown: /v1/runs shows a
// rediscovered orphan with orphan=true, and after its pgroup dies
// externally the row reports exit_code=-1.
func TestListRuns_MarksOrphanAndExitUnknown(t *testing.T) {
	reg := newOrphanTestEnv(t)

	pgid, kill := spawnPgroupChild(t, 30)
	writeTestState(t, "visible", pgid)

	rediscoverRuns(reg)
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	defer srv.Close()

	// Live state.
	resp, err := http.Get(srv.URL + "/v1/runs")
	require.NoError(t, err)
	var rows []runSummary
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&rows))
	resp.Body.Close()
	require.Len(t, rows, 1)
	assert.Equal(t, "visible", rows[0].Name)
	assert.True(t, rows[0].Orphan, "rediscovered row must be marked orphan")
	assert.True(t, rows[0].Detach)
	assert.False(t, rows[0].Exited)
	assert.Equal(t, pgid, rows[0].Pid, "pid column should be the pgroup leader")

	// Kill externally and re-list once the poller has caught up.
	kill()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp2, err := http.Get(srv.URL + "/v1/runs")
		require.NoError(t, err)
		var rows2 []runSummary
		require.NoError(t, json.NewDecoder(resp2.Body).Decode(&rows2))
		resp2.Body.Close()
		if len(rows2) == 1 && rows2[0].Exited {
			assert.Equal(t, -1, rows2[0].ExitCode, "orphan exit is unknown")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("orphan row never reflected exit")
}

// TestRediscover_IgnoresNonStateFiles: unrelated files in logsDir
// (log files, in-flight .tmp) are not treated as state.
func TestRediscover_IgnoresNonStateFiles(t *testing.T) {
	reg := newOrphanTestEnv(t)

	require.NoError(t, os.MkdirAll(logsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(logsDir, "foo.log"), []byte("output"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(logsDir, "foo.state.tmp"), []byte("{}"), 0o644))

	rediscoverRuns(reg)
	assert.Empty(t, reg.list())

	// Sibling files preserved untouched.
	_, err := os.Stat(filepath.Join(logsDir, "foo.log"))
	assert.NoError(t, err)
	_, err = os.Stat(filepath.Join(logsDir, "foo.state.tmp"))
	assert.NoError(t, err)
}

// TestRediscover_Idempotent: running rediscovery twice in a row
// leaves one row, not two — the second pass sees the registry already
// has the name and skips cleanly.
func TestRediscover_Idempotent(t *testing.T) {
	reg := newOrphanTestEnv(t)

	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	writeTestState(t, "stable", pgid)

	rediscoverRuns(reg)
	rediscoverRuns(reg)
	assert.Len(t, reg.list(), 1)
}

// Belt-and-suspenders: strings must not accidentally match
// unexpected file extensions. Keeps a surprise refactor honest.
func TestStateFilePath_HasDotStateSuffix(t *testing.T) {
	assert.True(t, strings.HasSuffix(stateFileForName("foo"), "/foo.state"))
}

// A state file whose leader PID another process now holds (a process
// that started at another time) is not this run's group: it is cleaned
// up, not registered, and the group of that PID is never signalled.
func TestRediscover_APgidAnotherProcessHoldsCleansState(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	holder, err := procid.Lookup(pgid)
	require.NoError(t, err)
	writeTestStateLeader(t, "reused", holder.Predecessor())

	rediscoverRuns(reg)

	assert.Nil(t, reg.lookup("reused"), "a group whose leader PID another process holds was registered")
	_, err = os.Stat(stateFileForName("reused"))
	assert.True(t, os.IsNotExist(err))
	alive, err := holder.Running()
	require.NoError(t, err)
	assert.True(t, alive)
}

// stopRun never signals a group whose leader PID another process holds.
func TestStopRun_NeverSignalsTheGroupOfAPIDAnotherProcessHolds(t *testing.T) {
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	holder, err := procid.Lookup(pgid)
	require.NoError(t, err)
	r := &run{name: "reused", leader: holder.Predecessor(), exitDone: make(chan struct{})}
	close(r.exitDone)

	stopRun(r)
	time.Sleep(200 * time.Millisecond)
	alive, err := holder.Running()
	require.NoError(t, err)
	assert.True(t, alive, "stopRun signalled a group whose leader only reused the PID")
}

// writeOlderState writes a version 1 state file, which recorded only the
// run's name and its group's ID.
func writeOlderState(t *testing.T, name string, pgid int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(logsDir, 0o755))
	body, err := json.Marshal(map[string]any{"version": 1, "name": name, "pgid": pgid, "started_at": time.Now().UTC()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(stateFileForName(name), body, 0o644))
}

// fakeProcView stands in for the guest's /proc: which live processes
// are in which group, their cgroups and argv. Membership is filtered by
// real liveness, so a stopped member leaves the group.
type fakeProcView struct {
	self       string
	members    map[int][]int
	cgroups    map[int]string
	argvs      map[int][]string
	membersErr error
}

func (f *fakeProcView) selfCgroup() (string, error) { return f.self, nil }

func (f *fakeProcView) groupMembers(pgid int) ([]int, error) {
	if f.membersErr != nil {
		return nil, f.membersErr
	}
	var live []int
	for _, pid := range f.members[pgid] {
		if syscall.Kill(pid, 0) == nil {
			live = append(live, pid)
		}
	}
	return live, nil
}

func (f *fakeProcView) cgroup(pid int) (string, error) {
	if cg, ok := f.cgroups[pid]; ok {
		return cg, nil
	}
	return "", procid.ErrGone
}

func (f *fakeProcView) argv(pid int) ([]string, error) {
	if a, ok := f.argvs[pid]; ok {
		return a, nil
	}
	return nil, procid.ErrGone
}

// useProcView makes rediscovery read v instead of /proc.
func useProcView(t *testing.T, v procView) {
	t.Helper()
	orig := guestProc
	guestProc = v
	t.Cleanup(func() { guestProc = orig })
}

const serveCgroup = "/system.slice/devm-serve.service"

// formerServeCgroup is the cgroup of the daemon's unit under the guest
// binary's former name, gdevm.
const formerServeCgroup = "/system.slice/gdevm-serve.service"

// runArgv is the argv devm serve starts bash with for run name.
func runArgv(name string) []string {
	return []string{"bash", "-c", "set -eo pipefail\ncd \"/x\"\n" + name + " \"$@\"", "devm-run"}
}

// formerRunArgv is the argv the daemon started bash with for run name
// under the guest binary's former name.
func formerRunArgv(name string) []string {
	a := runArgv(name)
	a[3] = "gdevm-run"
	return a
}

// spawnGroupWithExitedLeader starts a process group whose leader exits
// at once, leaving a backgrounded child in the group. It returns the
// group's ID and the child, which the test reaps.
func spawnGroupWithExitedLeader(t *testing.T) (pgid int, child *os.Process) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & echo $!")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	child, err = os.FindProcess(pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	return cmd.Process.Pid, child
}

// alive reports whether pid still runs (the grandchild here is
// launchd's to reap, so a gone one is ESRCH soon after it dies).
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// A state file from an older devm names a group but no identity for
// it. A group with a member in devm-serve's cgroup is a devm run: it
// is stopped, even when its leader has exited, and the stop is logged.
func TestRediscover_AnOlderRunInTheServiceCgroupIsStopped(t *testing.T) {
	for name, leaderExited := range map[string]bool{"leader alive": false, "leader exited": true} {
		t.Run(name, func(t *testing.T) {
			reg := newOrphanTestEnv(t)
			logged := captureLog(t)
			var pgid, member int
			if leaderExited {
				var child *os.Process
				pgid, child = spawnGroupWithExitedLeader(t)
				member = child.Pid
			} else {
				var kill func()
				pgid, kill = spawnPgroupChild(t, 30)
				defer kill()
				member = pgid
			}
			useProcView(t, &fakeProcView{
				self:    serveCgroup,
				members: map[int][]int{pgid: {member}},
				cgroups: map[int]string{member: serveCgroup},
				argvs:   map[int][]string{pgid: runArgv("web")},
			})
			writeOlderState(t, "web", pgid)

			rediscoverRuns(reg)

			require.Eventually(t, func() bool { return !alive(member) }, 5*time.Second, 20*time.Millisecond, "the older run was not stopped")
			_, err := os.Stat(stateFileForName("web"))
			assert.True(t, os.IsNotExist(err), "the older state file was left behind")
			assert.Nil(t, reg.lookup("web"))
			assert.Contains(t, logged.String(), fmt.Sprintf(`stopped run "web" (pgroup %d)`, pgid))
		})
	}
}

// A group with that ID but no member in devm-serve's cgroup is not the
// run (after a reboot, a new boot's process can hold the ID): the run
// has ended, so the file is removed and nothing is signalled.
func TestRediscover_AnOlderRunsGroupOutsideTheCgroupHasEnded(t *testing.T) {
	reg := newOrphanTestEnv(t)
	logged := captureLog(t)
	// The holder's leader has exited too, so only the cgroup can tell.
	pgid, child := spawnGroupWithExitedLeader(t)
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {child.Pid}},
		cgroups: map[int]string{child.Pid: "/system.slice/ssh.service"},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(child.Pid), "a group outside devm-serve's cgroup was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err), "the ended run's state file was kept")
	assert.Contains(t, logged.String(), fmt.Sprintf(`run "web" (pgroup %d), from a version 1 state file, has ended`, pgid))
	assert.NotContains(t, logged.String(), "error")
}

// When the group cannot be read, nothing is signalled: the error is
// logged and the file stays for the next start.
func TestRediscover_AnOlderRunThatCannotBeReadIsLeftAndLogged(t *testing.T) {
	reg := newOrphanTestEnv(t)
	logged := captureLog(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	useProcView(t, &fakeProcView{self: serveCgroup, membersErr: errors.New("open /proc: permission denied")})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(pgid), "a group that could not be read was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.NoError(t, err, "the state file of a group that could not be read was removed")
	assert.Contains(t, logged.String(), fmt.Sprintf(`error: run "web" (pgroup %d)`, pgid))
}

// A group in devm-serve's cgroup whose live leader is devm's bash for
// another run is that other run: the older file's run has ended.
func TestRediscover_AnOlderRunsGroupIDHeldByAnotherRunHasEnded(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {pgid}},
		cgroups: map[int]string{pgid: serveCgroup},
		argvs:   map[int][]string{pgid: runArgv("api")},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(pgid), "another run's group was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err))
}

// A guest upgraded from the binary's former name has the older runs of
// gdevm-serve.service: they live on in that unit's cgroup, beside devm
// serve's own, and are stopped like the runs in its own.
func TestRediscover_AnOlderRunInTheFormerUnitsCgroupIsStopped(t *testing.T) {
	reg := newOrphanTestEnv(t)
	logged := captureLog(t)
	pgid, child := spawnGroupWithExitedLeader(t)
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {child.Pid}},
		cgroups: map[int]string{child.Pid: formerServeCgroup},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	require.Eventually(t, func() bool { return !alive(child.Pid) }, 5*time.Second, 20*time.Millisecond, "the former unit's run was not stopped")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err), "the older state file was left behind")
	assert.Contains(t, logged.String(), fmt.Sprintf(`stopped run "web" (pgroup %d)`, pgid))
}

// Only the former unit's cgroup beside devm serve's own counts: the same
// unit name under another slice is not devm's.
func TestRediscover_AnOlderRunsGroupInAnotherSlicesFormerUnitHasEnded(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, child := spawnGroupWithExitedLeader(t)
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {child.Pid}},
		cgroups: map[int]string{child.Pid: "/user.slice/gdevm-serve.service"},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(child.Pid), "a group outside devm serve's slice was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err))
}

// A group whose live leader is the former daemon's bash for another run
// is that other run: the older file's run has ended.
func TestRediscover_AnOlderRunsGroupIDHeldByAFormerDaemonsRunHasEnded(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {pgid}},
		cgroups: map[int]string{pgid: formerServeCgroup},
		argvs:   map[int][]string{pgid: formerRunArgv("api")},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(pgid), "another run's group was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err))
}

// Older runs are stopped together, within one bound, so devm serve's
// listener is not held up one run at a time.
func TestRediscover_OlderRunsAreStoppedConcurrently(t *testing.T) {
	reg := newOrphanTestEnv(t)
	origGrace := olderRunStopGrace
	olderRunStopGrace = time.Second
	t.Cleanup(func() { olderRunStopGrace = origGrace })
	view := &fakeProcView{self: serveCgroup, members: map[int][]int{}, cgroups: map[int]string{}, argvs: map[int][]string{}}
	var members []int
	for _, name := range []string{"a", "b"} {
		// Ignores SIGTERM, so each takes the full grace and a SIGKILL.
		ready := filepath.Join(t.TempDir(), "ready")
		cmd := exec.Command("/bin/sh", "-c", `trap "" TERM; : > "$1"; while :; do sleep 1; done`, "sh", ready)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, cmd.Start())
		require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 5*time.Second, 10*time.Millisecond)
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		pid := cmd.Process.Pid
		view.members[pid] = []int{pid}
		view.cgroups[pid] = serveCgroup
		view.argvs[pid] = runArgv(name)
		members = append(members, pid)
		writeOlderState(t, name, pid)
	}
	useProcView(t, view)

	start := time.Now()
	rediscoverRuns(reg)
	elapsed := time.Since(start)

	for _, pid := range members {
		require.Eventually(t, func() bool { return !alive(pid) }, 5*time.Second, 20*time.Millisecond)
	}
	assert.GreaterOrEqual(t, elapsed, olderRunStopGrace, "the runs did not wait out their SIGTERM grace")
	assert.Less(t, elapsed, 2*olderRunStopGrace-200*time.Millisecond, "older runs were stopped one after another")
}

// The guest's /proc parsing: a stat line's process group, and a
// cgroup file's unit path under cgroup v2 or v1.
func TestParseStatPgrp(t *testing.T) {
	got, err := parseStatPgrp("4242 (a b) c) S 1 777 777 0 -1 4194560\n")
	require.NoError(t, err)
	assert.Equal(t, 777, got)
	_, err = parseStatPgrp("4242 (x) S")
	assert.Error(t, err)
}

func TestParseUnitCgroup(t *testing.T) {
	got, err := parseUnitCgroup("0::/system.slice/devm-serve.service\n")
	require.NoError(t, err)
	assert.Equal(t, "/system.slice/devm-serve.service", got)
	got, err = parseUnitCgroup("12:cpu,cpuacct:/system.slice/devm-serve.service\n1:name=systemd:/system.slice/devm-serve.service\n0::/\n")
	require.NoError(t, err)
	assert.Equal(t, "/system.slice/devm-serve.service", got, "under v1 the systemd hierarchy names the unit")
	_, err = parseUnitCgroup("12:cpu:/x\n")
	assert.Error(t, err)
}

// devm serve itself must run in its unit's cgroup for the older-run
// rule to mean anything: anywhere else it cannot confirm a group.
func TestServeCgroupMustBeTheUnit(t *testing.T) {
	assert.NoError(t, checkServeCgroup("/system.slice/devm-serve.service"))
	assert.Error(t, checkServeCgroup("/system.slice/gdevm-serve.service"))
	assert.Error(t, checkServeCgroup("/user.slice/user-1000.slice/session-1.scope"))
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// An older state file whose group has no members left has ended: it is
// removed.
func TestRediscover_AnOlderStateFilesEndedGroupIsRemoved(t *testing.T) {
	reg := newOrphanTestEnv(t)
	useProcView(t, &fakeProcView{self: serveCgroup, members: map[int][]int{}})
	writeOlderState(t, "done", 4242)

	rediscoverRuns(reg)

	_, err := os.Stat(stateFileForName("done"))
	assert.True(t, os.IsNotExist(err))
}

// A leader that exec'd into the run's own program (web() { exec
// uvicorn …; }) is still the run: with a member in the cgroup and a
// leader that is not devm's bash for another run, the run is stopped.
func TestRediscover_AnOlderRunWhoseLeaderExecdIsStopped(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {pgid}},
		cgroups: map[int]string{pgid: serveCgroup},
		argvs:   map[int][]string{pgid: {"uvicorn", "app:app", "--port", "8000"}},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	require.Eventually(t, func() bool { return !alive(pgid) }, 5*time.Second, 20*time.Millisecond, "an older run whose leader exec'd was not stopped")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err))
}

// An older file naming devm serve's own process group (its ID reused
// by devm serve after a reboot) has ended: nothing is signalled. The
// child stands in for devm serve's group, so a missing guard kills the
// child rather than this test's own group.
func TestRediscover_AnOlderRunsGroupThatIsDevmServesOwnHasEnded(t *testing.T) {
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	origGroup := serveGroup
	serveGroup = func() int { return pgid }
	t.Cleanup(func() { serveGroup = origGroup })
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {pgid}},
		cgroups: map[int]string{pgid: serveCgroup},
		argvs:   map[int][]string{pgid: runArgv("web")},
	})
	writeOlderState(t, "web", pgid)

	rediscoverRuns(reg)

	time.Sleep(200 * time.Millisecond)
	assert.True(t, alive(pgid), "devm serve's own group was signalled")
	_, err := os.Stat(stateFileForName("web"))
	assert.True(t, os.IsNotExist(err))
}

// devm serve's own group is its process group.
func TestServeGroupIsTheProcessGroup(t *testing.T) {
	assert.Equal(t, syscall.Getpgrp(), serveGroup())
}

// blockingProcView is fakeProcView with one of its reads stuck, as a
// /proc read of a process in D state is. The read returns an error once
// the test ends.
type blockingProcView struct {
	*fakeProcView
	stuck   string
	release chan struct{}
}

func (b *blockingProcView) block(op string) error {
	if op != b.stuck {
		return nil
	}
	<-b.release
	return errors.New("released")
}

func (b *blockingProcView) selfCgroup() (string, error) {
	if err := b.block("selfCgroup"); err != nil {
		return "", err
	}
	return b.fakeProcView.selfCgroup()
}

func (b *blockingProcView) groupMembers(pgid int) ([]int, error) {
	if err := b.block("groupMembers"); err != nil {
		return nil, err
	}
	return b.fakeProcView.groupMembers(pgid)
}

func (b *blockingProcView) cgroup(pid int) (string, error) {
	if err := b.block("cgroup"); err != nil {
		return "", err
	}
	return b.fakeProcView.cgroup(pid)
}

func (b *blockingProcView) argv(pid int) ([]string, error) {
	if err := b.block("argv"); err != nil {
		return nil, err
	}
	return b.fakeProcView.argv(pid)
}

// A /proc read that never returns (a process stuck in D state) must not
// hold up devm serve's startup: rediscovery gives up on that read, logs
// an error naming the run and the process, signals nothing and keeps the
// file for the next start.
func TestRediscover_AStuckProcReadIsBounded(t *testing.T) {
	for _, op := range []string{"selfCgroup", "groupMembers", "cgroup", "argv"} {
		t.Run(op, func(t *testing.T) {
			reg := newOrphanTestEnv(t)
			logged := captureLog(t)
			shortenProcReadBound(t, 100*time.Millisecond)
			pgid, kill := spawnPgroupChild(t, 30)
			defer kill()
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			useProcView(t, &blockingProcView{
				fakeProcView: &fakeProcView{
					self:    serveCgroup,
					members: map[int][]int{pgid: {pgid}},
					cgroups: map[int]string{pgid: serveCgroup},
					argvs:   map[int][]string{pgid: runArgv("web")},
				},
				stuck:   op,
				release: release,
			})
			writeOlderState(t, "web", pgid)

			done := make(chan struct{})
			go func() {
				rediscoverRuns(reg)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("rediscovery is still blocked on a stuck %s read", op)
			}

			assert.True(t, alive(pgid), "a group whose read timed out was signalled")
			_, err := os.Stat(stateFileForName("web"))
			assert.NoError(t, err, "the state file of a run whose read timed out was removed")
			assert.Contains(t, logged.String(), fmt.Sprintf(`error: run "web" (pgroup %d)`, pgid))
			assert.Contains(t, logged.String(), "timed out after 100ms")
		})
	}
}

// A run of the same name started while an older run is being stopped
// writes its own state file; the stop removes only the file it read.
func TestRediscover_AnOlderRunsStopNeverRemovesANewerStateFile(t *testing.T) {
	reg := newOrphanTestEnv(t)
	origGrace := olderRunStopGrace
	olderRunStopGrace = time.Second
	t.Cleanup(func() { olderRunStopGrace = origGrace })
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/sh", "-c", `trap "" TERM; : > "$1"; while :; do sleep 1; done`, "sh", ready)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 5*time.Second, 10*time.Millisecond)
	pgid := cmd.Process.Pid
	useProcView(t, &fakeProcView{
		self:    serveCgroup,
		members: map[int][]int{pgid: {pgid}},
		cgroups: map[int]string{pgid: serveCgroup},
		argvs:   map[int][]string{pgid: runArgv("web")},
	})
	writeOlderState(t, "web", pgid)
	newer := []byte(`{"version":3,"name":"web"}`)
	go func() {
		time.Sleep(300 * time.Millisecond) // while the stop waits out its grace
		_ = os.WriteFile(stateFileForName("web"), newer, 0o644)
	}()

	rediscoverRuns(reg)

	got, err := os.ReadFile(stateFileForName("web"))
	require.NoError(t, err, "the stop removed the newer run's state file")
	assert.Equal(t, newer, got)
}

// A current-version run whose liveness check never returns is kept: it
// is registered, so its name stays taken and `devm runs` lists it, its
// file stays, and the stuck check is logged as an error.
func TestRediscover_AStuckLivenessCheckKeepsTheRun(t *testing.T) {
	// Seams first, so they are restored only after the poller has ended.
	shortenProcReadBound(t, 100*time.Millisecond)
	release, _ := stuckGroupAlive(t, false, nil)
	reg := newOrphanTestEnv(t)
	logged := captureLog(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	defer release()
	writeTestState(t, "web", pgid)

	done := make(chan struct{})
	go func() {
		rediscoverRuns(reg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rediscovery is still blocked on a stuck liveness check")
	}

	r := reg.lookup("web")
	require.NotNil(t, r, "a run whose liveness check timed out was not registered")
	assert.True(t, isOrphan(r))
	assert.Equal(t, pgid, r.leader.PID())
	_, err := os.Stat(stateFileForName("web"))
	assert.NoError(t, err, "the state file of a run whose liveness check timed out was removed")
	_, ok := reg.startExclusive("web", &run{name: "web", exitDone: make(chan struct{})})
	assert.False(t, ok, "a same-name start was let in alongside the kept run")
	assert.Contains(t, logged.String(), fmt.Sprintf(`rediscover: error: run "web" (pid %d)`, pgid))
	assert.Contains(t, logged.String(), "timed out after 100ms")
}

// shortenProcReadBound sets procReadBound for the test. Call it before
// newOrphanTestEnv, so it is restored only after the pollers have ended.
func shortenProcReadBound(t *testing.T, d time.Duration) {
	t.Helper()
	orig := procReadBound
	procReadBound = d
	t.Cleanup(func() { procReadBound = orig })
}

// syncBuffer is a log sink a test can read while another goroutine
// logs to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stuckGroupAlive makes every liveness check block until release
// returns, then answer with alive and err. It counts the checks
// started. Call it before newOrphanTestEnv, so groupAlive is restored
// only after the pollers have ended, and release in the test body.
func stuckGroupAlive(t *testing.T, alive bool, err error) (release func(), calls *atomic.Int32) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	calls = &atomic.Int32{}
	orig := groupAlive
	groupAlive = func(procid.Process) (bool, error) {
		calls.Add(1)
		<-ch
		return alive, err
	}
	t.Cleanup(func() { groupAlive = orig })
	return release, calls
}

// A /v1/stop whose check of the group never returns is an error naming
// the run and saying its state could not be verified; nothing is
// signalled and the run stays registered.
func TestStopRun_AStuckCheckFailsTheStopAndSignalsNothing(t *testing.T) {
	shortenProcReadBound(t, 100*time.Millisecond)
	release, _ := stuckGroupAlive(t, false, errors.New("released"))
	reg := newOrphanTestEnv(t)
	defer release()
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	leader, err := procid.Lookup(pgid)
	require.NoError(t, err)
	_, ok := reg.startExclusive("web", &run{name: "web", leader: leader, detach: true, exitDone: make(chan struct{})})
	require.True(t, ok)
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(srv.URL+"/v1/stop?name=web", "", nil)
	require.NoError(t, err, "the stop did not return")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(body), `run "web"`)
	assert.Contains(t, string(body), "could not verify")
	assert.Contains(t, string(body), "timed out after 100ms")
	assert.True(t, alive(pgid), "a run whose check timed out was signalled")
	assert.NotNil(t, reg.lookup("web"), "a run whose stop failed was unregistered")
}

// An orphan's poll that never returns is logged as an error, and the
// poller keeps polling on its interval by waiting on that same check:
// it never starts a second one alongside it.
func TestPollOrphanExit_AStuckPollIsLoggedAndNeverPiledUp(t *testing.T) {
	shortenProcReadBound(t, 30*time.Millisecond)
	release, calls := stuckGroupAlive(t, false, nil)
	newOrphanTestEnv(t)
	logged := captureLog(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	defer release()
	leader, err := procid.Lookup(pgid)
	require.NoError(t, err)
	r := &run{name: "web", leader: leader, exitDone: make(chan struct{}), pollerDone: make(chan struct{})}

	go pollOrphanExit(r)

	require.Eventually(t, func() bool { return strings.Count(logged.String(), "timed out after 30ms") >= 3 }, 5*time.Second, 10*time.Millisecond,
		"the poller did not log each stuck poll and keep polling")
	assert.Equal(t, int32(1), calls.Load(), "the poller started a check while another was still stuck")
	assert.Contains(t, logged.String(), fmt.Sprintf(`orphan "web": error: poll process group %d`, pgid))

	// Once the stuck check returns "gone", the poller ends the run.
	release()
	select {
	case <-r.exitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the poller did not act on the check once it returned")
	}
	<-r.pollerDone
	assert.Equal(t, int32(1), calls.Load())
}

// stopViaHTTP registers a run for the live group pgid under name and
// POSTs /v1/stop for it, returning the status and body.
func stopViaHTTP(t *testing.T, reg *runRegistry, name string, pgid int) (int, string) {
	t.Helper()
	leader, err := procid.Lookup(pgid)
	require.NoError(t, err)
	_, ok := reg.startExclusive(name, &run{name: name, leader: leader, detach: true, exitDone: make(chan struct{})})
	require.True(t, ok)
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(srv.URL+"/v1/stop?name="+name, "", nil)
	require.NoError(t, err, "the stop did not return")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// A run that has not exited once the grace after SIGKILL runs out fails
// the stop: the error names the run, and it stays registered.
func TestStopRun_ARunThatOutlivesSIGKILLFailsTheStop(t *testing.T) {
	reg := newOrphanTestEnv(t)
	origGrace := stopRunGrace
	stopRunGrace = 100 * time.Millisecond
	t.Cleanup(func() { stopRunGrace = origGrace })
	// Ignores SIGTERM; nothing closes its run's exitDone, as for a
	// group that SIGKILL does not end.
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/sh", "-c", `trap "" TERM; : > "$1"; while :; do sleep 1; done`, "sh", ready)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 5*time.Second, 10*time.Millisecond)

	status, body := stopViaHTTP(t, reg, "web", cmd.Process.Pid)

	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Contains(t, body, `run "web"`)
	assert.Contains(t, body, "did not exit after SIGKILL")
	assert.NotNil(t, reg.lookup("web"), "a run whose stop failed was unregistered")
}

// A signal that fails for any reason but the group being gone fails the
// stop: the SIGTERM error reaches the caller, no SIGKILL is tried, and
// the run stays registered.
func TestStopRun_AFailedSignalFailsTheStop(t *testing.T) {
	for name, tc := range map[string]struct {
		checkErr, killErr error
		want              string
		kills             int32
	}{
		"the check fails": {checkErr: errors.New("read /proc/1/stat: input/output error"), want: "input/output error", kills: 0},
		"the kill fails":  {killErr: syscall.EPERM, want: syscall.EPERM.Error(), kills: 1},
	} {
		t.Run(name, func(t *testing.T) {
			origGrace := stopRunGrace
			stopRunGrace = 100 * time.Millisecond
			t.Cleanup(func() { stopRunGrace = origGrace })
			var checks, kills atomic.Int32
			origAlive, origKill := groupAlive, killGroup
			groupAlive = func(procid.Process) (bool, error) { checks.Add(1); return tc.checkErr == nil, tc.checkErr }
			killGroup = func(int, syscall.Signal) error { kills.Add(1); return tc.killErr }
			t.Cleanup(func() { groupAlive, killGroup = origAlive, origKill })
			reg := newOrphanTestEnv(t)
			pgid, kill := spawnPgroupChild(t, 30)
			defer kill()

			status, body := stopViaHTTP(t, reg, "web", pgid)

			assert.Equal(t, http.StatusInternalServerError, status)
			assert.Contains(t, body, `run "web": SIGTERM process group`)
			assert.Contains(t, body, tc.want)
			assert.NotContains(t, body, "SIGKILL")
			assert.Equal(t, int32(1), checks.Load(), "the stop went on past a failed SIGTERM")
			assert.Equal(t, tc.kills, kills.Load(), "the stop went on past a failed SIGTERM")
			assert.NotNil(t, reg.lookup("web"), "a run whose stop failed was unregistered")
		})
	}
}

// A group that is already gone while its run is not yet marked exited
// fails the stop with that reason: no signal is claimed.
func TestStopRun_AGoneGroupNotMarkedExitedSaysSo(t *testing.T) {
	origGrace := stopRunGrace
	stopRunGrace = 100 * time.Millisecond
	t.Cleanup(func() { stopRunGrace = origGrace })
	origAlive := groupAlive
	groupAlive = func(procid.Process) (bool, error) { return false, nil }
	t.Cleanup(func() { groupAlive = origAlive })
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()

	status, body := stopViaHTTP(t, reg, "web", pgid)

	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Contains(t, body, fmt.Sprintf(`stop run "web": process group %d is gone, but the run was not marked exited within 100ms`, pgid))
	assert.NotContains(t, body, "SIGKILL")
	assert.NotContains(t, body, "was sent")
	assert.NotNil(t, reg.lookup("web"))
}

// Stops of a run whose check is stuck share that one check with the
// poller and the startup check that timed out: however many stops
// come, one check is ever in flight.
func TestStopRun_StuckStopsShareOneCheck(t *testing.T) {
	shortenProcReadBound(t, 100*time.Millisecond)
	release, calls := stuckGroupAlive(t, false, nil)
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()
	defer release()
	writeTestState(t, "web", pgid)
	rediscoverRuns(reg)
	require.NotNil(t, reg.lookup("web"))
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	defer srv.Close()

	const n = 5
	bodies := make(chan string, n)
	for range n {
		go func() {
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Post(srv.URL+"/v1/stop?name=web", "", nil)
			if err != nil {
				bodies <- err.Error()
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			bodies <- fmt.Sprintf("%d %s", resp.StatusCode, b)
		}()
	}
	for range n {
		assert.Contains(t, <-bodies, "500 stop run \"web\": could not verify its state")
	}
	assert.Equal(t, int32(1), calls.Load(), "a stop started a check while another was still stuck")
	assert.True(t, alive(pgid))
}

// A group that SIGTERM was sent to and that is gone by the SIGKILL
// check, while its run is not yet marked exited, fails the stop with
// that reason: SIGKILL is neither sent nor claimed.
func TestStopRun_AGroupGoneAtTheSIGKILLCheckSaysSo(t *testing.T) {
	origGrace := stopRunGrace
	stopRunGrace = 100 * time.Millisecond
	t.Cleanup(func() { stopRunGrace = origGrace })
	var checks, kills atomic.Int32
	origAlive, origKill := groupAlive, killGroup
	groupAlive = func(procid.Process) (bool, error) { return checks.Add(1) == 1, nil }
	killGroup = func(int, syscall.Signal) error { kills.Add(1); return nil }
	t.Cleanup(func() { groupAlive, killGroup = origAlive, origKill })
	reg := newOrphanTestEnv(t)
	pgid, kill := spawnPgroupChild(t, 30)
	defer kill()

	status, body := stopViaHTTP(t, reg, "web", pgid)

	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Contains(t, body, fmt.Sprintf(`stop run "web": process group %d is gone, but the run was not marked exited within 100ms`, pgid))
	assert.NotContains(t, body, "after SIGKILL")
	assert.Equal(t, int32(2), checks.Load())
	assert.Equal(t, int32(1), kills.Load(), "SIGKILL was sent to a gone group")
	assert.NotNil(t, reg.lookup("web"))
}
