package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/guestpath"
	"github.com/mdubb86/devm/internal/procid"
	"golang.org/x/sys/unix"
)

// logsDir holds per-run merged stdout+stderr. Package var so tests
// can override to a t.TempDir() without colliding with real guest
// state. Production value is set by the service unit's LogsDirectory=
// directive and defaults to /var/log/devm.
var logsDir = func() string {
	if d := os.Getenv("DEVM_SERVE_LOGS_DIR"); d != "" {
		return d
	}
	return "/var/log/devm"
}()

// Frame types for the /v1/run streaming response body. One byte of
// type + 4 bytes big-endian length + payload. stdout and stderr are
// merged under frameOutput for v1; a reader that needs separation
// can split via `2>/dev/null` inside the function.
const (
	frameOutput byte = 0
	frameExit   byte = 2
)

// lookupLeader identifies a run's group leader just after it starts;
// tests replace it to fail the lookup.
var lookupLeader = procid.Lookup

// lookupRunLeader is lookupLeader for a just-started bash, bounded.
// Each start has the only caller for its bash, so the lookup is its own:
// it never joins another, which could be of an earlier bash that held
// the same PID.
func lookupRunLeader(pid int) (procid.Process, error) {
	lookup := lookupLeader
	return bounded(fmt.Sprintf("look up pid %d", pid), func() (procid.Process, error) { return lookup(pid) })
}

// gracefulStopTimeout is the SIGTERM→SIGKILL window applied when
// stopping a run, either from /v1/stop or from an attached client
// disconnect. Long enough for a well-behaved service to run its own
// cleanup; short enough that a wedged process doesn't block the
// operator's follow-up `devm stop`.
const gracefulStopTimeout = 5 * time.Second

// stopRunGrace is how long stopRun waits for a run to exit after
// SIGTERM, and then after SIGKILL; tests shorten it.
var stopRunGrace = gracefulStopTimeout

// run is one active or recently-exited bash invocation of a named
// function from the project's commands manifest.
type run struct {
	name string
	cmd  *exec.Cmd
	// leader is the run's process-group leader as it started: bash,
	// which setpgid made the leader, so its PID is the group's ID.
	// Signals go to the group only while it is still this run's
	// (procid.SignalGroup).
	leader    procid.Process
	startedAt time.Time
	detach    bool
	logPath   string

	// attachedCh carries output copies to the attached client, if
	// one is attached. Buffered so a slow network doesn't block the
	// forwarder, which drops output when the buffer is full rather
	// than back-pressure bash (the log file keeps it).
	//
	// The handler sets it under attachedMu before bash starts and
	// clears it when it returns; runOutput.pass reads it under
	// attachedMu. Nothing closes it.
	attachedMu sync.Mutex
	attachedCh chan []byte

	// Signaled once bash has exited and its exit code is settled.
	// Readers of exitCode must wait on this channel first.
	exitDone chan struct{}
	exitCode int

	// reaperDone is closed once the reaper goroutine (first-party
	// runs) has fully returned, including state-file cleanup. Nil
	// for orphan runs that had no reaper. Tests wait on it before
	// restoring globals the reaper reads.
	reaperDone chan struct{}

	// outputDone is closed once the output forwarder (first-party runs)
	// has returned. Nil for orphan runs. Tests wait on it before
	// clearing hooks the forwarder calls.
	outputDone chan struct{}
	// pollerDone is closed once pollOrphanExit returns, including
	// state-file cleanup. Nil for first-party runs. Tests wait on it
	// before restoring globals the poller reads.
	pollerDone chan struct{}
}

// runRegistry tracks the in-flight runs by name. Mutex-guarded map,
// one run per name (concurrent same-name /v1/run returns 409).
type runRegistry struct {
	mu   sync.Mutex
	runs map[string]*run
}

func newRunRegistry() *runRegistry {
	return &runRegistry{runs: make(map[string]*run)}
}

// startExclusive registers r under name only if no live run with
// that name exists. Returns an existing run if one is already live,
// so the caller can distinguish "collision" from a clean start.
func (reg *runRegistry) startExclusive(name string, r *run) (existing *run, ok bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if prior, present := reg.runs[name]; present {
		// A prior run that has already exited is not a collision —
		// clean it up and let the new run take the slot.
		select {
		case <-prior.exitDone:
			delete(reg.runs, name)
		default:
			return prior, false
		}
	}
	reg.runs[name] = r
	return nil, true
}

// unregister removes name from the registry. Idempotent.
func (reg *runRegistry) unregister(name string) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	delete(reg.runs, name)
}

// lookup returns the registered run for name, or nil if absent.
func (reg *runRegistry) lookup(name string) *run {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.runs[name]
}

// list returns a snapshot of registered runs for /v1/runs.
func (reg *runRegistry) list() []*run {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	out := make([]*run, 0, len(reg.runs))
	for _, r := range reg.runs {
		out = append(out, r)
	}
	return out
}

// runRequest is the /v1/run POST body shape. Cwd is sent because
// devm serve runs under systemd (its own cwd is /) while the
// client runs under the user's shell — cwd tells the server which
// repo the client is "in" for manifest resolution.
type runRequest struct {
	Cwd    string            `json:"cwd"`
	Name   string            `json:"name"`
	Args   []string          `json:"args,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
	Detach bool              `json:"detach,omitempty"`
}

// runResponse is the body of a 201 Created after a detached start.
// For attached runs the body is the framed stream; this type only
// serializes to the client when detach=true.
type runResponse struct {
	Name      string    `json:"name"`
	Pid       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// handleRun implements POST /v1/run. See the design notes at the top
// of the file for stream framing and lifecycle.
func handleRun(reg *runRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req runRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "parse body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Name == "" {
			http.Error(w, "name is required", http.StatusBadRequest)
			return
		}
		if req.Cwd == "" {
			http.Error(w, "cwd is required", http.StatusBadRequest)
			return
		}

		// Server-side validation against the commands manifest.
		// Matches the pre-fix devm run shape: same manifest, same
		// findRepo, same registered check — authoritative here so a
		// malicious client can't inject arbitrary function names.
		m, err := loadManifest()
		if err != nil {
			http.Error(w, "load manifest: "+err.Error(), http.StatusInternalServerError)
			return
		}
		cwd := req.Cwd
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = resolved
		}
		repoName, guestPath, ok := findRepo(m, cwd)
		if !ok {
			http.Error(w, "cwd is not inside a registered repo", http.StatusBadRequest)
			return
		}
		if !registered(m.Repos[repoName].Commands, req.Name) {
			http.Error(w, fmt.Sprintf("command %s not registered in repo %s", req.Name, repoName), http.StatusBadRequest)
			return
		}

		// Prepare run state before spawning so a collision rejects
		// without leaving a process behind.
		r1 := &run{
			name:       req.Name,
			startedAt:  time.Now().UTC(),
			detach:     req.Detach,
			logPath:    filepath.Join(logsDir, req.Name+".log"),
			exitDone:   make(chan struct{}),
			reaperDone: make(chan struct{}),
			outputDone: make(chan struct{}),
		}
		if existing, ok := reg.startExclusive(req.Name, r1); !ok {
			http.Error(w, fmt.Sprintf("a run named %q is already active (pid %d)", existing.name, existing.leader.PID()), http.StatusConflict)
			return
		}

		// Everything from here onward either succeeds AND leaves r1
		// in the registry, or unregisters r1 before returning an
		// error to the client.
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			reg.unregister(req.Name)
			http.Error(w, "mkdir logs dir: "+err.Error(), http.StatusInternalServerError)
			return
		}
		logFile, err := os.OpenFile(r1.logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			reg.unregister(req.Name)
			http.Error(w, "open log file: "+err.Error(), http.StatusInternalServerError)
			return
		}

		scriptBody := buildRunScript(guestPath, req.Name)
		bashArgv := append([]string{"bash", "-c", scriptBody, runBashNames[0]}, req.Args...)
		cmd := exec.Command("/bin/bash", bashArgv[1:]...)
		cmd.Path = "/bin/bash"
		cmd.Args = bashArgv
		cmd.Env = envMapToSlice(req.Env)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		pipeR, pipeW, err := os.Pipe()
		var out *runOutput
		if err == nil {
			out, err = newRunOutput(pipeR, logFile, r1)
		}
		if err != nil {
			if pipeR != nil {
				pipeR.Close()
				pipeW.Close()
			}
			logFile.Close()
			reg.unregister(req.Name)
			http.Error(w, "pipe: "+err.Error(), http.StatusInternalServerError)
			return
		}
		cmd.Stdout = pipeW
		cmd.Stderr = pipeW
		// An attached client's channel is in place before bash starts,
		// so it gets bash's first output too.
		var attachedCh chan []byte
		if !req.Detach {
			attachedCh = make(chan []byte, 64)
			r1.attachedMu.Lock()
			r1.attachedCh = attachedCh
			r1.attachedMu.Unlock()
			defer func() {
				r1.attachedMu.Lock()
				r1.attachedCh = nil
				r1.attachedMu.Unlock()
			}()
		}
		if err := cmd.Start(); err != nil {
			pipeR.Close()
			pipeW.Close()
			logFile.Close()
			reg.unregister(req.Name)
			http.Error(w, "start bash: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// Close the parent's write end so EOF reaches the forwarder
		// when bash exits.
		pipeW.Close()
		// bash is this process's child and is not reaped before the
		// reaper waits for it, so the process holding its PID now is
		// bash.
		leader, err := lookupRunLeader(cmd.Process.Pid)
		if err != nil {
			// bash may already have started the function's first
			// command, so the whole group goes. Until Wait reaps bash
			// it holds the group's ID, so this reaches no other group.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			pipeR.Close()
			logFile.Close()
			reg.unregister(req.Name)
			http.Error(w, "look up bash: "+err.Error(), http.StatusInternalServerError)
			return
		}
		r1.cmd = cmd
		r1.leader = leader

		// Persist rediscovery state right after Start+pgid so a
		// crash between here and the handler returning still leaves
		// a usable state file. Non-fatal: if the write fails the
		// run proceeds, we just lose the ability to rediscover it
		// after a restart.
		if err := writeRunState(r1); err != nil {
			log.Printf("writeRunState %q: %v (rediscovery after restart will miss this run)", r1.name, err)
		}

		// Output forwarder: fan-out from pipeR to log file (always)
		// and to r1.attachedCh (if set, non-blocking drop on full).
		go out.forward()

		// Reaper: waits for bash, records exit code, signals
		// exitDone. Starts immediately so even detached runs settle
		// their exit code when the process ends.
		go func() {
			defer close(r1.reaperDone)
			err := cmd.Wait()
			runEventForTest("reaped")
			// What bash wrote is in the pipe now; pass it on before
			// exitDone, which ends an attached stream.
			out.drain()
			code := 0
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					code = exitErr.ExitCode()
				} else {
					code = -1
				}
			}
			r1.exitCode = code
			// Clean up the rediscovery state file BEFORE signaling
			// exitDone — otherwise a waiter unblocking on exitDone
			// might read logsDir after a test has restored it to a
			// different value, and removeRunState would target the
			// wrong directory. Prod effect is identical (we are not
			// racing anything there); test observability is what
			// requires the ordering.
			removeRunState(r1.name)
			close(r1.exitDone)
			// Leave r1 in the registry briefly so `devm runs`
			// right after exit can still report the final state;
			// startExclusive will reap on the next run with the
			// same name.
		}()

		runEventForTest("started")

		// Detached: respond 201 and return. Forwarder + reaper keep
		// working in the background.
		if req.Detach {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(runResponse{
				Name:      r1.name,
				Pid:       r1.cmd.Process.Pid,
				StartedAt: r1.startedAt,
			})
			return
		}

		// Attached: stream frames to the client from the channel
		// registered before bash started.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		streamAttached(w, flusher, r1, attachedCh, r.Context())
	}
}

// streamAttached forwards bytes from attachedCh to w as framed
// chunks and handles the three terminal conditions: client
// disconnected (SIGTERM the run), bash exited (send exit frame and
// return), or stream error (return).
func streamAttached(w io.Writer, flusher http.Flusher, r1 *run, attachedCh <-chan []byte, ctx interface {
	Done() <-chan struct{}
}) {
	for {
		select {
		case chunk, ok := <-attachedCh:
			if !ok {
				return
			}
			if err := writeFrame(w, frameOutput, chunk); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-r1.exitDone:
			runEventForTest("exit-seen")
			// Pass on what is queued now, then the exit frame: the
			// reaper queued everything bash wrote before it closed
			// exitDone. Output queued later comes from processes
			// bash left running, which could keep the channel from
			// ever emptying.
			for n := len(attachedCh); n > 0; n-- {
				_ = writeFrame(w, frameOutput, <-attachedCh)
				runEventForTest("catch-up-frame")
			}
			code := make([]byte, 4)
			binary.BigEndian.PutUint32(code, uint32(r1.exitCode)) //nolint:gosec // narrow range
			_ = writeFrame(w, frameExit, code)
			runEventForTest("exit-frame")
			if flusher != nil {
				flusher.Flush()
			}
			return
		case <-ctx.Done():
			// Client disconnected while the run was still alive.
			// Attached runs stop on disconnect; detached runs do
			// not — and we're only here in attached mode.
			if err := stopRun(r1); err != nil {
				log.Printf("attached run %q: error: client disconnected: %v", r1.name, err)
			}
			return
		}
	}
}

// writeFrame emits one length-prefixed frame to w.
func writeFrame(w io.Writer, typ byte, payload []byte) error {
	header := make([]byte, 5)
	header[0] = typ
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload))) //nolint:gosec // payload size bounded
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// stopRun sends SIGTERM to the run's process group, waits up to
// stopRunGrace, then SIGKILL, and waits up to stopRunGrace again.
// Idempotent against an already-exited run: a group that is gone, or
// whose ID another process now holds, is not signalled (signalGroup).
// Anything else that keeps it from stopping the run is an error, and
// the run stays registered: a signal that fails, a check of the group
// that times out (that signal is not sent), or a run not marked exited
// in time.
func stopRun(r1 *run) error {
	termSent, err := signalGroup(r1.leader, syscall.SIGTERM)
	if errors.Is(err, errProcReadTimedOut) {
		return fmt.Errorf("stop run %q: could not verify its state, so nothing was signalled: %w", r1.name, err)
	} else if err != nil {
		return fmt.Errorf("stop run %q: SIGTERM process group %d: %w", r1.name, r1.leader.PID(), err)
	}
	if !termSent {
		return awaitGoneRun(r1)
	}
	select {
	case <-r1.exitDone:
		return nil
	case <-time.After(stopRunGrace):
	}
	killSent, err := signalGroup(r1.leader, syscall.SIGKILL)
	if errors.Is(err, errProcReadTimedOut) {
		return fmt.Errorf("stop run %q: SIGTERM was sent, but its state could not be verified for SIGKILL, which was not sent: %w", r1.name, err)
	} else if err != nil {
		return fmt.Errorf("stop run %q: SIGTERM was sent; SIGKILL process group %d: %w", r1.name, r1.leader.PID(), err)
	}
	if !killSent {
		return awaitGoneRun(r1)
	}
	select {
	case <-r1.exitDone:
		return nil
	case <-time.After(stopRunGrace):
		return fmt.Errorf("stop run %q: process group %d did not exit after SIGKILL within %s", r1.name, r1.leader.PID(), stopRunGrace)
	}
}

// awaitGoneRun waits up to stopRunGrace for a run whose group is gone
// to be marked exited, by its reaper or poller.
func awaitGoneRun(r1 *run) error {
	select {
	case <-r1.exitDone:
		return nil
	case <-time.After(stopRunGrace):
		return fmt.Errorf("stop run %q: process group %d is gone, but the run was not marked exited within %s", r1.name, r1.leader.PID(), stopRunGrace)
	}
}

// stopRunLimit is the longest stopRun can take: two graces and two
// bounded checks of the group.
func stopRunLimit() time.Duration { return 2*stopRunGrace + 2*procReadBound }

// envMapToSlice converts a {KEY: val} map into the []string form
// exec.Cmd.Env expects. Deterministic order for readable tests.
func envMapToSlice(m map[string]string) []string {
	if m == nil {
		return os.Environ()
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// loadManifest reads the commands manifest from
// DEVM_COMMANDS_MANIFEST or the compiled-in default. Separated so
// the server and the client can share the exact lookup.
func loadManifest() (manifest, error) {
	path := os.Getenv("DEVM_COMMANDS_MANIFEST")
	if path == "" {
		path = guestpath.CommandsManifest
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return manifest{}, err
	}
	return m, nil
}

// readFrame reads one frame from r. Returns the type byte, the
// payload, or an error. Used by the client and by tests.
func readFrame(r *bufio.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(header[1:])
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return header[0], payload, nil
}

// runOutput passes a run's output from its pipe to its log file and its
// attached client. Each read and the passing-on of what it read happen
// under mu, so once drain holds mu, everything read before is passed on.
// The forwarder closes the pipe only under mu, after setting ended, so
// drain never reads a closed pipe.
type runOutput struct {
	mu        sync.Mutex
	pipe      *os.File
	raw       syscall.RawConn
	log       *os.File
	run       *run
	buf       []byte
	ended     bool
	logFailed bool
}

func newRunOutput(pipe, logFile *os.File, r *run) (*runOutput, error) {
	raw, err := pipe.SyscallConn()
	if err != nil {
		return nil, err
	}
	return &runOutput{pipe: pipe, raw: raw, log: logFile, run: r, buf: make([]byte, 4096)}, nil
}

// forward passes output on as it arrives, until every writer has
// closed the pipe.
func (o *runOutput) forward() {
	defer close(o.run.outputDone)
	defer runEventForTest("output-ended")
	for {
		var ended bool
		err := o.raw.Read(func(fd uintptr) bool {
			o.mu.Lock()
			defer o.mu.Unlock()
			n, err := o.readOnce(fd, len(o.buf))
			if errors.Is(err, syscall.EAGAIN) {
				return false
			}
			if err != nil {
				log.Printf("run %q: error: read its output: %v", o.run.name, err)
			}
			ended = n == 0 || err != nil
			o.ended = ended
			return true
		})
		if err != nil {
			log.Printf("run %q: error: read its output: %v", o.run.name, err)
		}
		if err != nil || ended {
			o.mu.Lock()
			o.ended = true
			o.pipe.Close()
			o.log.Close()
			o.mu.Unlock()
			return
		}
	}
}

// drain passes on what was in the pipe when it started, without waiting
// for more: a pipe is FIFO, so that is everything written before. Bytes a
// background process writes meanwhile are left to the forwarder.
func (o *runOutput) drain() {
	runEventForTest("catching-up")
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ended {
		return
	}
	err := o.raw.Control(func(fd uintptr) {
		queued, err := unix.IoctlGetInt(int(fd), fionread)
		if err != nil {
			log.Printf("run %q: error: size the output bash left: %v", o.run.name, err)
			return
		}
		for queued > 0 {
			n, err := o.readOnce(fd, min(queued, len(o.buf)))
			if err != nil && !errors.Is(err, syscall.EAGAIN) {
				log.Printf("run %q: error: read the output bash left: %v", o.run.name, err)
			}
			if n <= 0 || err != nil {
				return
			}
			queued -= n
		}
	})
	if err != nil {
		log.Printf("run %q: error: read the output bash left: %v", o.run.name, err)
	}
}

// readOnce reads at most max bytes from the pipe once and passes on what
// it read; the caller holds mu. EINTR is retried.
func (o *runOutput) readOnce(fd uintptr, max int) (int, error) {
	for {
		n, err := syscall.Read(int(fd), o.buf[:max])
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if n > 0 {
			o.pass(o.buf[:n])
		}
		return n, err
	}
}

func (o *runOutput) pass(p []byte) {
	runEventForTest("forward")
	if _, err := o.log.Write(p); err != nil && !o.logFailed {
		o.logFailed = true
		log.Printf("run %q: error: write its log: %v", o.run.name, err)
	}
	o.run.attachedMu.Lock()
	ch := o.run.attachedCh
	o.run.attachedMu.Unlock()
	if ch != nil {
		chunk := make([]byte, len(p))
		copy(chunk, p)
		select {
		case ch <- chunk:
		default:
			// Attached buffer full; drop rather than block. The log
			// file still records it.
		}
	}
	runEventForTest("forwarded")
}
