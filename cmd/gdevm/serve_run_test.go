package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/procid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// newTestServeEnv stands up a running httptest.Server backed by the
// real devm serve handler, with a test manifest + test rc files +
// a per-test logsDir. Returns (serverURL, cleanupFn, cwdDir): the
// cwdDir is a fake "repo root" that findRepo will match so /v1/run's
// manifest resolution succeeds.
func newTestServeEnv(t *testing.T) (string, func(), string) {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	// Resolve symlinks (macOS t.TempDir is /var/folders/... which is
	// a symlink to /private/var/folders/...) so cwd matches guestPath
	// once findRepo resolves both sides via EvalSymlinks.
	resolved, err := filepath.EvalSymlinks(repoDir)
	require.NoError(t, err)
	repoDir = resolved

	// Manifest: one repo at repoDir with two registered commands.
	manifestPath := filepath.Join(base, "commands.json")
	manifestJSON := fmt.Sprintf(`{"repos":{"myrepo":{"guestPath":%q,"commands":["say_hi","sleep_long","exit_seven","fork_child","spew"]}}}`, repoDir)
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifestJSON), 0o644))
	t.Setenv("DEVM_COMMANDS_MANIFEST", manifestPath)

	// Stub devm.sh defining the registered functions.
	shPath := filepath.Join(base, "devm.sh")
	shBody := `
say_hi() {
  echo "hi from say_hi"
  echo "args: $*"
  echo "zero: $0"
}
sleep_long() {
  echo "sleep_long started pid=$$"
  sleep 60
  echo "sleep_long done"
}
exit_seven() {
  echo "about to exit 7"
  exit 7
}
fork_child() {
  sleep 60 &
  echo $! > "$CHILD_PID_FILE"
  wait
}
spew() {
  /usr/bin/yes &
  echo "spew started"
}
`
	require.NoError(t, os.WriteFile(shPath, []byte(shBody), 0o644))

	// Override seams.
	origDevmSh, origDevmMeSh, origLogsDir := guestDevmShPath, guestDevmMeShPath, logsDir
	guestDevmShPath = shPath
	guestDevmMeShPath = filepath.Join(base, "devm.me.sh") // intentionally missing — script's [ -f ] guard handles it
	logsDir = filepath.Join(base, "logs")

	reg := newRunRegistry()
	srv := httptest.NewServer(buildServeHandlerWithRoot(time.Now(), "", "/", reg))
	cleanup := func() {
		srv.Close()
		// SIGKILL any run processes still alive so their reapers
		// unblock, then wait for every reaper/poller in reg to finish
		// — the reaper reads logsDir via removeRunState and would
		// race the restore below otherwise.
		for _, r := range reg.list() {
			if r.cmd != nil && r.cmd.Process != nil {
				_ = syscall.Kill(-r.leader.PID(), syscall.SIGKILL)
			}
		}
		for _, r := range reg.list() {
			if r.reaperDone != nil {
				<-r.reaperDone
			}
			if r.outputDone != nil {
				<-r.outputDone
			}
			if r.pollerDone != nil {
				<-r.pollerDone
			}
		}
		guestDevmShPath = origDevmSh
		guestDevmMeShPath = origDevmMeSh
		logsDir = origLogsDir
	}
	return srv.URL, cleanup, repoDir
}

// decodeAttachedResponse reads frames from an attached /v1/run
// response body and returns (concatenated stdout+stderr output,
// exit code, error).
func decodeAttachedResponse(body *bufio.Reader) (string, int, error) {
	var out bytes.Buffer
	for {
		typ, payload, err := readFrame(body)
		if err != nil {
			return out.String(), -1, err
		}
		switch typ {
		case frameOutput:
			out.Write(payload)
		case frameExit:
			if len(payload) != 4 {
				return out.String(), -1, fmt.Errorf("malformed exit frame len=%d", len(payload))
			}
			return out.String(), int(int32(binary.BigEndian.Uint32(payload))), nil
		default:
			return out.String(), -1, fmt.Errorf("unknown frame type %d", typ)
		}
	}
}

func postRun(t *testing.T, serverURL string, req runRequest) *http.Response {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	r, err := http.NewRequest(http.MethodPost, serverURL+"/v1/run", bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	require.NoError(t, err)
	return resp
}

// TestRun_Attached_StreamsOutputAndExit pins the happy path: an
// attached run streams back the function's output as frame-type 0
// chunks and ends with a frame-type 2 exit code matching the
// function's exit.
func TestRun_Attached_StreamsOutputAndExit(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{
		Cwd:  repoDir,
		Name: "say_hi",
		Args: []string{"world", "friends"},
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	out, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "hi from say_hi")
	assert.Contains(t, out, "args: world friends")
}

// A run's bash is named devm-run: it is what the function sees as $0,
// and what bash's own error messages start with.
func TestRun_TheRunsBashIsNamedDevmRun(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi"})
	defer resp.Body.Close()
	out, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "zero: devm-run\n")
}

// runEvents closes a channel per run event, the first time it happens;
// each test's block function (useRunEvents) decides where to wait.
type runEvents struct {
	mu   sync.Mutex
	seen map[string]chan struct{}
}

func (e *runEvents) ch(event string) chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.seen[event]
	if !ok {
		c = make(chan struct{})
		e.seen[event] = c
	}
	return c
}

func (e *runEvents) fire(event string) {
	c := e.ch(event)
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-c:
	default:
		close(c)
	}
}

func useRunEvents(t *testing.T, block func(e *runEvents, event string)) {
	t.Helper()
	e := &runEvents{seen: map[string]chan struct{}{}}
	runEventHookForTest = func(event string) {
		block(e, event)
		e.fire(event)
	}
	t.Cleanup(func() { runEventHookForTest = nil })
}

// An attached run streams the output bash wrote before its exit frame,
// even when bash is reaped before that output is passed on.
func TestRun_Attached_OutputBashLeftPrecedesTheExitFrame(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	useRunEvents(t, func(e *runEvents, event string) {
		if event == "forward" {
			// Hold the output until the stream has sent its exit frame,
			// or the reaper waits for it.
			select {
			case <-e.ch("exit-frame"):
			case <-e.ch("catching-up"):
			}
		}
	})

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi", Args: []string{"x"}})
	defer resp.Body.Close()
	out, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "hi from say_hi\nargs: x\nzero: devm-run\n")
}

// An attached run streams output bash writes the moment it starts.
func TestRun_Attached_StreamsOutputWrittenAtStart(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	useRunEvents(t, func(e *runEvents, event string) {
		if event == "started" {
			// Hold the handler until the first output has been passed on.
			<-e.ch("forwarded")
		}
	})

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi", Args: []string{"x"}})
	defer resp.Body.Close()
	out, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, out, "hi from say_hi\nargs: x\nzero: devm-run\n")
}

// A run whose output ends before the reaper passes on what bash left is
// an ordinary run: nothing is logged as an error.
func TestRun_OutputEndingBeforeTheReaperLogsNoError(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	logged := captureLog(t)
	useRunEvents(t, func(e *runEvents, event string) {
		if event == "reaped" {
			<-e.ch("output-ended")
		}
	})

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi"})
	defer resp.Body.Close()
	_, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.NotContains(t, logged.String(), "error")
}

// awaitExitFrame decodes an attached response, and fails the test if no
// exit frame arrives within 3s. The decoding goroutine never touches t.
func awaitExitFrame(t *testing.T, resp *http.Response) int {
	t.Helper()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		_, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
		done <- result{code, err}
	}()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		return r.code
	case <-time.After(3 * time.Second):
		t.Fatal("no exit frame 3s after the run started")
		return 0
	}
}

// forwardedTicks lets a hook wait for the forwarder to pass on more
// output, or for the test to give up.
type forwardedTicks struct {
	ch     chan struct{}
	giveUp chan struct{}
}

func newForwardedTicks() *forwardedTicks {
	return &forwardedTicks{ch: make(chan struct{}, 1), giveUp: make(chan struct{})}
}

func (f *forwardedTicks) tick() {
	select {
	case f.ch <- struct{}{}:
	default:
	}
}

// await waits for n passes after now, or until the test gives up.
func (f *forwardedTicks) await(n int) {
	select {
	case <-f.ch:
	default:
	}
	for ; n > 0; n-- {
		select {
		case <-f.ch:
		case <-f.giveUp:
			return
		}
	}
}

// A background process that writes without pause after bash exits does
// not hold off the exit frame, however slowly output is passed on. The
// hook holds the reaper until the writer's output is flowing, and slows
// every pass so the writer keeps the pipe full, which also bounds the
// log file it fills.
func TestRun_Attached_ABackgroundWriterDoesNotHoldOffTheExit(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	ticks := newForwardedTicks()
	// Runs before cleanup, so a hold the test no longer needs ends.
	defer close(ticks.giveUp)
	var passes atomic.Int32
	writing := make(chan struct{})
	useRunEvents(t, func(e *runEvents, event string) {
		switch event {
		case "forward":
			if passes.Add(1) == 5 {
				close(writing)
			}
			time.Sleep(time.Millisecond)
		case "reaped":
			// The writer's output is flowing before the reaper drains.
			select {
			case <-writing:
			case <-ticks.giveUp:
			}
		}
	})

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "spew"})
	defer resp.Body.Close()
	assert.Equal(t, 0, awaitExitFrame(t, resp))
}

// The attached stream sends its exit frame after the output queued when
// it saw bash exit, even while a background process keeps queueing more.
// The hook holds the stream once it has seen the exit until more output
// is queued, and after each output frame until one more is.
func TestRun_Attached_ABackgroundWriterDoesNotHoldOffTheExitFrame(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	ticks := newForwardedTicks()
	defer close(ticks.giveUp)
	useRunEvents(t, func(e *runEvents, event string) {
		switch event {
		case "forwarded":
			ticks.tick()
		case "exit-seen":
			ticks.await(2)
		case "catch-up-frame":
			ticks.await(1)
		}
	})

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "spew"})
	defer resp.Body.Close()
	assert.Equal(t, 0, awaitExitFrame(t, resp))
}

// TestRun_Attached_PropagatesNonZeroExit pins exit-code preservation.
func TestRun_Attached_PropagatesNonZeroExit(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "exit_seven"})
	defer resp.Body.Close()
	_, code, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	assert.Equal(t, 7, code)
}

// TestRun_Detached_Returns201AndKeepsRunning pins that detach=true
// gets a 201 immediately and the bash child is still alive after
// the HTTP exchange completes.
func TestRun_Detached_Returns201AndKeepsRunning(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{
		Cwd: repoDir, Name: "sleep_long", Detach: true,
	})
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var r runResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&r))
	assert.Equal(t, "sleep_long", r.Name)
	assert.Greater(t, r.Pid, 0)

	// Prove the process is still alive after the POST returns.
	require.NoError(t, syscall.Kill(r.Pid, 0), "detached run must survive its HTTP request")

	// Cleanup: stop it.
	stopURL := serverURL + "/v1/stop?name=sleep_long"
	stopResp, err := http.Post(stopURL, "", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, stopResp.StatusCode)
	stopResp.Body.Close()
	// Short wait for the process to actually exit.
	time.Sleep(200 * time.Millisecond)
	assert.Error(t, syscall.Kill(r.Pid, 0), "expected process gone after /v1/stop")
}

// TestRun_ClientDisconnectStopsRun pins the attached contract: when
// the client closes the connection, the server SIGTERMs the pgroup
// and the bash child dies within gracefulStopTimeout. This is the
// Mac-side-exec-dies case translated to the server-side design.
func TestRun_ClientDisconnectStopsRun(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	// Send the request on a context we can cancel to force the
	// disconnect. No httptest.Client timeout; we cancel manually.
	body, _ := json.Marshal(runRequest{Cwd: repoDir, Name: "sleep_long"})
	req, _ := http.NewRequest(http.MethodPost, serverURL+"/v1/run", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	// Use a client that returns immediately as the response body
	// starts streaming (so we can read a chunk, confirm bash is
	// alive, then cancel).
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	// Read one output frame to prove bash is up; grab the pid via
	// /v1/runs so we can poll liveness after disconnect.
	br := bufio.NewReader(resp.Body)
	typ, _, err := readFrame(br)
	require.NoError(t, err)
	require.Equal(t, frameOutput, typ, "expected first frame to be output")

	// Grab the pid via /v1/runs.
	listResp, err := http.Get(serverURL + "/v1/runs")
	require.NoError(t, err)
	var rows []runSummary
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&rows))
	listResp.Body.Close()
	require.Len(t, rows, 1)
	pid := rows[0].Pid
	require.NoError(t, syscall.Kill(pid, 0), "bash child should be alive before disconnect")

	// Disconnect. Closing the body signals the server-side request
	// context cancellation.
	resp.Body.Close()

	// Wait up to gracefulStopTimeout+2s for the process to die.
	deadline := time.Now().Add(gracefulStopTimeout + 2*time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return // process gone — success
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("bash child (pid %d) still alive after disconnect + grace window", pid)
}

// TestRun_ConcurrentSameNameReturns409 pins the exclusivity rule.
func TestRun_ConcurrentSameNameReturns409(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	// Start a detached sleep_long so a slot is held.
	first := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "sleep_long", Detach: true})
	require.Equal(t, http.StatusCreated, first.StatusCode)
	first.Body.Close()
	defer func() {
		_, _ = http.Post(serverURL+"/v1/stop?name=sleep_long", "", nil)
	}()

	second := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "sleep_long", Detach: true})
	defer second.Body.Close()
	assert.Equal(t, http.StatusConflict, second.StatusCode)
}

// TestRun_UnknownNameReturns400 pins server-side manifest
// validation: the server is authoritative, so a malicious or buggy
// client can't inject arbitrary function names.
func TestRun_UnknownNameReturns400(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "nope_not_registered"})
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	body, _ := readAll(resp.Body)
	assert.Contains(t, body, "not registered in repo")
}

// TestRun_CwdOutsideRepoReturns400 pins the other arm of
// server-side validation.
func TestRun_CwdOutsideRepoReturns400(t *testing.T) {
	serverURL, cleanup, _ := newTestServeEnv(t)
	defer cleanup()

	resp := postRun(t, serverURL, runRequest{Cwd: "/tmp", Name: "say_hi"})
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// TestStop_UnknownReturns404 pins the not-found path.
func TestStop_UnknownReturns404(t *testing.T) {
	serverURL, cleanup, _ := newTestServeEnv(t)
	defer cleanup()

	resp, err := http.Post(serverURL+"/v1/stop?name=ghost", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestLogs_HistoricalServesFile pins that logs survive the run's
// own exit and can still be fetched via /v1/logs.
func TestLogs_HistoricalServesFile(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	// Run a short attached run so we have a completed log.
	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "say_hi", Args: []string{"forever"}})
	_, _, err := decodeAttachedResponse(bufio.NewReader(resp.Body))
	require.NoError(t, err)
	resp.Body.Close()

	// GET /v1/logs?name=say_hi — no follow.
	logResp, err := http.Get(serverURL + "/v1/logs?name=say_hi")
	require.NoError(t, err)
	defer logResp.Body.Close()
	require.Equal(t, http.StatusOK, logResp.StatusCode)
	body, _ := readAll(logResp.Body)
	assert.Contains(t, body, "hi from say_hi")
	assert.Contains(t, body, "args: forever")
}

// TestLogs_FollowStreamsLiveBytes pins that follow=true picks up
// bytes written AFTER the follower attached.
func TestLogs_FollowStreamsLiveBytes(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	// Start a run that prints every 200ms.
	// Add a special function to the test env for this one test.
	appendTestFunction(t, "chatty", `
chatty() {
  for i in $(seq 1 10); do
    echo "tick-$i"
    sleep 0.1
  done
}
`)

	// Start it detached so it keeps writing while we read logs.
	start := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "chatty", Detach: true})
	require.Equal(t, http.StatusCreated, start.StatusCode)
	start.Body.Close()
	defer func() { _, _ = http.Post(serverURL+"/v1/stop?name=chatty", "", nil) }()

	// Open follow and read until we see tick-5 or more.
	logResp, err := http.Get(serverURL + "/v1/logs?name=chatty&follow=true")
	require.NoError(t, err)
	defer logResp.Body.Close()
	require.Equal(t, http.StatusOK, logResp.StatusCode)

	scanner := bufio.NewScanner(logResp.Body)
	seen := map[string]bool{}
	deadline := time.Now().Add(5 * time.Second)
	for scanner.Scan() && time.Now().Before(deadline) {
		line := scanner.Text()
		seen[line] = true
		if seen["tick-1"] && seen["tick-5"] {
			return // success
		}
	}
	t.Fatalf("did not see tick-1 and tick-5 in follow stream; got: %v", seen)
}

// TestRuns_ListsActiveWithPid pins the /v1/runs shape.
func TestRuns_ListsActiveWithPid(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()

	start := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "sleep_long", Detach: true})
	require.Equal(t, http.StatusCreated, start.StatusCode)
	start.Body.Close()
	defer func() { _, _ = http.Post(serverURL+"/v1/stop?name=sleep_long", "", nil) }()

	resp, err := http.Get(serverURL + "/v1/runs")
	require.NoError(t, err)
	defer resp.Body.Close()
	var rows []runSummary
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&rows))
	require.Len(t, rows, 1)
	assert.Equal(t, "sleep_long", rows[0].Name)
	assert.True(t, rows[0].Detach)
	assert.False(t, rows[0].Exited)
	assert.Greater(t, rows[0].Pid, 0)
}

// appendTestFunction appends a bash function definition to the test
// env's devm.sh. Tests that need a custom function call this before
// their first postRun.
func appendTestFunction(t *testing.T, name, body string) {
	t.Helper()
	f, err := os.OpenFile(guestDevmShPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString(body)
	require.NoError(t, err)
	// Also register in the manifest.
	manifestPath := os.Getenv("DEVM_COMMANDS_MANIFEST")
	raw, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	var m struct {
		Repos map[string]struct {
			GuestPath string   `json:"guestPath"`
			Commands  []string `json:"commands"`
		} `json:"repos"`
	}
	require.NoError(t, json.Unmarshal(raw, &m))
	repo := m.Repos["myrepo"]
	repo.Commands = append(repo.Commands, name)
	m.Repos["myrepo"] = repo
	out, err := json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath, out, 0o644))
}

func readAll(r interface {
	Read(p []byte) (n int, err error)
}) (string, error) {
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if err != nil {
			if err.Error() == "EOF" {
				return sb.String(), nil
			}
			return sb.String(), err
		}
	}
}

// A run whose leader cannot be identified once bash has started is
// ended whole: the command bash already started goes with it, rather
// than running on untracked.
func TestRun_ALeaderLookupFailureStopsTheWholeGroup(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	orig := lookupLeader
	lookupLeader = func(int) (procid.Process, error) {
		// Fail only once bash has started its child.
		for i := 0; i < 500; i++ {
			if b, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(b))) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return procid.Process{}, errors.New("lookup failed")
	}
	t.Cleanup(func() { lookupLeader = orig })

	resp := postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "fork_child", Detach: true, Env: map[string]string{"CHILD_PID_FILE": pidFile}})
	resp.Body.Close()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	b, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	require.Eventually(t, func() bool { return syscall.Kill(child, 0) != nil }, 5*time.Second, 20*time.Millisecond,
		"the command bash started outlived its run")
}

// A leader lookup that never returns fails the start, bounded, and the
// whole group goes, as for any failed lookup.
func TestRun_AStuckLeaderLookupFailsTheStart(t *testing.T) {
	serverURL, cleanup, repoDir := newTestServeEnv(t)
	defer cleanup()
	shortenProcReadBound(t, 100*time.Millisecond)
	release := make(chan struct{})
	defer close(release)
	orig := lookupLeader
	lookupLeader = func(int) (procid.Process, error) {
		<-release
		return procid.Process{}, errors.New("released")
	}
	t.Cleanup(func() { lookupLeader = orig })

	done := make(chan *http.Response, 1)
	go func() {
		done <- postRun(t, serverURL, runRequest{Cwd: repoDir, Name: "sleep_long", Detach: true})
	}()
	select {
	case resp := <-done:
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Contains(t, string(body), "timed out after 100ms")
	case <-time.After(5 * time.Second):
		t.Fatal("the start is still blocked on a stuck leader lookup")
	}
}

// Each run's leader lookup reads its own process: a stuck lookup of an
// earlier bash that held the same PID is never joined.
func TestRun_ALeaderLookupNeverJoinsAnEarlierStuckOne(t *testing.T) {
	shortenProcReadBound(t, 100*time.Millisecond)
	release := make(chan struct{})
	defer close(release)
	orig := lookupLeader
	t.Cleanup(func() { lookupLeader = orig })
	lookupLeader = func(int) (procid.Process, error) {
		<-release
		return procid.Process{}, errors.New("released")
	}
	pid := os.Getpid()
	_, err := lookupRunLeader(pid)
	require.ErrorIs(t, err, errProcReadTimedOut)

	// A later bash holding the same PID.
	want, err := procid.Lookup(pid)
	require.NoError(t, err)
	lookupLeader = func(int) (procid.Process, error) { return want, nil }
	got, err := lookupRunLeader(pid)
	require.NoError(t, err, "the lookup joined an earlier bash's stuck lookup")
	assert.Equal(t, want, got)
}

// fionread counts the bytes queued in a pipe; drain relies on it, and
// darwin's value is written out by hand.
func TestFionreadCountsTheBytesQueuedInAPipe(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	_, err = w.Write(make([]byte, 1234))
	require.NoError(t, err)
	raw, err := r.SyscallConn()
	require.NoError(t, err)
	var queued int
	var ioctlErr error
	require.NoError(t, raw.Control(func(fd uintptr) { queued, ioctlErr = unix.IoctlGetInt(int(fd), fionread) }))
	require.NoError(t, ioctlErr)
	assert.Equal(t, 1234, queued)
}

// A run's log file that cannot be written is reported, once per run.
func TestRunOutput_AFailedLogWriteIsReportedOnce(t *testing.T) {
	logged := captureLog(t)
	path := filepath.Join(t.TempDir(), "web.log")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	readOnly, err := os.Open(path)
	require.NoError(t, err)
	defer readOnly.Close()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	o, err := newRunOutput(r, readOnly, &run{name: "web"})
	require.NoError(t, err)

	o.pass([]byte("one"))
	o.pass([]byte("two"))

	assert.Equal(t, 1, strings.Count(logged.String(), `run "web": error: write its log:`), logged.String())
}
