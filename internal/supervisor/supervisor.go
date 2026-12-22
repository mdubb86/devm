// Package supervisor manages the daemon's long-lived child processes:
// each project's Tart VM and iron-proxy. It wraps go.viam.com/utils/pexec
// for the core lifecycle.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/setsidshim/shimargs"
	"go.uber.org/zap"
	"go.viam.com/utils/pexec"
)

// adoptedStopGrace is how long Stop's adopted-path waits for SIGTERM
// to actually kill the process before escalating to SIGKILL. Matches
// pexec's StopTimeout (see ProcessConfig.StopTimeout below) so shutdown
// budget is uniform across managed and adopted entries — callers like
// apply-iron-proxy that immediately re-bind the process's ports need
// this to be a real wait, not a fire-and-forget SIGTERM.
const adoptedStopGrace = 10 * time.Second

// sigkillGrace is the additional wait after SIGKILL escalation. SIGKILL
// is instant at the kernel level, but user-space visible port release
// on macOS can take a few hundred ms in pathological cases.
const sigkillGrace = 2 * time.Second

// shimChildTimeout bounds how long a run started behind a shim waits
// for the shim to start its child. The shim starts it first thing,
// about 0.1 s after its exec at normal priority, but a loaded Mac at
// background priority has taken over 2 s; this bound is for a shim
// that is broken, not slow.
const shimChildTimeout = 10 * time.Second

// ErrNotFound is returned by Stop/Status when the key isn't registered.
var ErrNotFound = errors.New("supervisor: key not found")

// ErrExitedAtOnce is wrapped in Spawn's error when the first run started
// but had exited before Spawn could record it.
var ErrExitedAtOnce = errors.New("exited at once")

// ErrPresent is returned by Spawn when the supervisor already holds a
// process for the key: one it spawned (running, down between runs, or
// ended) or a live one it adopted. The caller stops it first.
var ErrPresent = errors.New("supervisor: key already present")

// Role identifies the kind of supervised child.
type Role string

const (
	RoleVM    Role = "vm"
	RoleProxy Role = "proxy" // iron-proxy
)

// Key is the registry key: one process per (project_id, role).
type Key struct {
	ProjectID string
	Role      Role
}

// String returns the canonical id for this key.
func (k Key) String() string {
	return fmt.Sprintf("%s/%s", k.ProjectID, k.Role)
}

// logContext is what the supervisor logs about k's process with: its
// exits and restarts happen long after any request, so the context
// carries only k's project.
func (k Key) logContext() context.Context {
	return daemonlog.WithProject(context.Background(), k.ProjectID)
}

// State is a snapshot for `devm status` / admin queries.
type State struct {
	Present bool // is the key registered?
	Running bool // is the process running right now?
	PID     int  // 0 if not running
}

// Supervisor manages a set of (key → managed process) entries, at
// most one per key. Two classes coexist:
//   - pexec-managed: spawned this daemon's lifetime via Spawn /
//     SpawnBehindShim. Get full lifecycle, auto-restart with backoff,
//     output to a writer the caller supplies (Spawn) or to a log
//     store the shim writes (SpawnBehindShim).
//   - adopted: discovered post-daemon-restart via Adopt. Only the PID
//     is tracked; no auto-restart, no output.
//
// For iron-proxy, pexec-managed entries wrap the child in a setsid
// shim (see internal/setsidshim) via SpawnBehindShim. The shim is what
// pexec sees; the actual iron-proxy is the shim's child in a different
// session. Stop signals iron-proxy's PID directly (not the shim) — the
// shim deliberately ignores SIGTERM so launchd's bootout of the daemon
// can't reach through it to kill iron-proxy. Each run behind a shim
// records the shim's child as it starts; Adopt already records the
// correct PID (post-restart, the shim's child is what
// DiscoverIronProxies finds by matching the iron-proxy binary in
// argv[0]).
type Supervisor struct {
	pm      pexec.ProcessManager
	mu      sync.Mutex
	adopted map[Key]procid.Process // adopted-from-prior-daemon → its process
	managed map[Key]*managedRun    // pexec-managed spawn → its runs; see managedRun

	// onAdoptedExit is told of each adopted process that exits while
	// still adopted (not through Stop); exitedBeforeHandler holds the
	// ones that exited before it was set. Guarded by mu.
	onAdoptedExit       func(Key)
	exitedBeforeHandler []Key
	// adoptedUnwatched holds the adopted processes no exit watcher
	// watches (setting one up failed): reading their status forgets
	// them once they have exited. Guarded by mu.
	adoptedUnwatched map[Key]procid.Process
}

// RestartDelay is how long after a process's unexpected exit it is run
// again the first time: the supervisor's own restart of a spawned
// process, and an OnAdoptedExit handler's of an adopted one.
const RestartDelay = time.Second

// restartDelayCap bounds the restart backoff.
const restartDelayCap = 30 * time.Second

// RestartBackoff is the supervisor's restart backoff: RestartDelay
// first, doubling up to 30 s while runs keep failing. The supervisor
// restarts a spawned process with it; an OnAdoptedExit handler that
// runs an adopted process again waits with it.
type RestartBackoff struct{ b *backoffState }

// NewRestartBackoff starts a RestartBackoff.
func NewRestartBackoff() *RestartBackoff {
	return &RestartBackoff{b: newBackoff(RestartDelay, restartDelayCap)}
}

// Next returns the delay to wait before the next run.
func (r *RestartBackoff) Next() time.Duration { return r.b.next() }

// managedRun is one Spawn's process across its runs. pexec never
// restarts it: pexec's restart rewrites the managed process's command,
// which its UnixPid reads without pexec's lock, so a PID read could race
// a restart. Instead OnUnexpectedExit declines pexec's restart and asks
// for one here, and a watcher started by the supervisor, once pexec has
// let the exited run go (its Wait returns), starts a fresh managed
// process from the same config: a run's command never changes, and the
// watcher, which started it, records its PID.
type managedRun struct {
	cfg pexec.ProcessConfig
	// shim is set for a spawn whose process is a setsid shim: each run
	// records the shim's child, the process Stop signals.
	shim bool
	// disable is set by DisableRestart and Stop before an expected exit,
	// which OnUnexpectedExit then lets end the process for good.
	disable atomic.Bool
	// restart is set by OnUnexpectedExit when a run's exit should be
	// followed by another run.
	restart atomic.Bool

	// Guarded by Supervisor.mu.
	proc pexec.ManagedProcess
	pid  int
	// child is the current run's shim child: nil when the spawn has no
	// shim, once the run has ended or been stopped, or when the run's
	// child had already exited when it was looked up.
	child *procid.Process
	// self is the current run's process (the shim, behind one); nil
	// when it had already exited and been reaped when it was looked up.
	self *procid.Process
	// out is where every run's output goes; closeOut closes it once the
	// last run is over.
	out io.WriteCloser
	// settled is closed once Spawn has decided whether the first run
	// counts as spawned; recorded is true when it did.
	settled  chan struct{}
	recorded atomic.Bool
	// procStopped is set once Stop has asked pexec to stop proc,
	// whatever it answered. A later Stop never asks again: pexec's
	// second Stop waits for the run to end, which a process its first
	// Stop failed to end never does, and that wait would hold s.mu.
	// Later Stops check self directly instead.
	procStopped bool
	// restarting is true while the supervisor runs the process again on
	// exit; false once a run ended with no restart asked for (disabled,
	// declined by the exit handler, or the process was stopped) or a
	// restart failed to start.
	restarting bool
}

// New returns a Supervisor holding no processes.
func New() *Supervisor {
	pm := pexec.NewProcessManager(zap.NewNop().Sugar())
	// Flip the manager into "started" mode so AddProcessFromConfig
	// actually starts the child instead of just registering it.
	_ = pm.Start(context.Background())
	return &Supervisor{
		pm:               pm,
		adopted:          map[Key]procid.Process{},
		managed:          map[Key]*managedRun{},
		adoptedUnwatched: map[Key]procid.Process{},
	}
}

// Adopt registers an externally-running process (e.g., one inherited
// from a prior daemon instance after a restart). The supervisor only
// knows its identity — no output, no auto-restart on crash. Stop on
// an adopted key signals SIGTERM. A process that exits without Stop is
// forgotten the moment it exits, and the OnAdoptedExit handler is told.
//
// p is the process as its caller found it (procid.Lookup, at the moment
// the caller saw its PID), so a PID the system has since given to
// another process is never taken for it: Adopt returns procid.ErrGone for a p
// that has exited.
//
// Adopt refuses a key the supervisor already holds (ErrPresent), as
// Spawn does: a spawned process, or a live adopted one. Replacing it
// would leave it running untracked. A dead adopted PID is replaced.
func (s *Supervisor) Adopt(k Key, p procid.Process) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refusePresent(k); err != nil {
		return fmt.Errorf("supervisor.Adopt(%s, pid %d): %w", k, p.PID(), err)
	}
	running, err := p.Running()
	if err != nil {
		return fmt.Errorf("supervisor.Adopt(%s, pid %d): %w", k, p.PID(), err)
	}
	if !running {
		return fmt.Errorf("supervisor.Adopt(%s, pid %d): %w", k, p.PID(), procid.ErrGone)
	}
	s.adopted[k] = p
	delete(s.adoptedUnwatched, k)
	go s.watchAdopted(k, p)
	return nil
}

// OnAdoptedExit sets h to be told of every adopted process that exits
// unexpectedly (not through Stop): the ones that exited before this
// call at once, each later one as it exits. The supervisor cannot run
// an adopted process again itself (it never had its command); h is
// where that happens, after RestartDelay. h runs without the
// supervisor's lock held.
func (s *Supervisor) OnAdoptedExit(h func(Key)) {
	s.mu.Lock()
	s.onAdoptedExit = h
	earlier := s.exitedBeforeHandler
	s.exitedBeforeHandler = nil
	s.mu.Unlock()
	for _, k := range earlier {
		h(k)
	}
}

// watchAdopted waits for k's adopted process p to exit, then forgets it
// and tells the OnAdoptedExit handler, unless p is no longer k's adopted
// process by then: Stop, which forgets it before it lets go of s.mu,
// ended it.
//
// Each watch blocks one OS thread in a kevent or poll call for as long
// as the process runs. Adopted processes are one iron-proxy per running
// project, so that is a handful of threads; a
// supervisor adopting many more would share one kqueue instead.
func (s *Supervisor) watchAdopted(k Key, p procid.Process) {
	if err := waitExitFn(p); err != nil {
		daemonlog.Errorf(k.logContext(), "supervisor: %s: cannot watch adopted pid %d for exit: %v; its exit is not reported, and it is forgotten only once its status is read after it exits", k, p.PID(), err)
		s.mu.Lock()
		if cur, ok := s.adopted[k]; ok && cur == p {
			s.adoptedUnwatched[k] = p
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	if cur, ok := s.adopted[k]; !ok || cur != p {
		s.mu.Unlock()
		return
	}
	delete(s.adopted, k)
	h := s.onAdoptedExit
	if h == nil {
		s.exitedBeforeHandler = append(s.exitedBeforeHandler, k)
	}
	s.mu.Unlock()
	daemonlog.Errorf(k.logContext(), "supervisor: %s: adopted pid %d exited", k, p.PID())
	if h != nil {
		h(k)
	}
}

// adoptedRunning reports whether k's adopted process still runs. Its
// exit watcher (watchAdopted) and Stop forget it, so the watcher always
// sees, and reports, an exit; one no watcher watches is forgotten here
// once it has exited. The caller holds s.mu.
func (s *Supervisor) adoptedRunning(k Key) (procid.Process, bool) {
	p, ok := s.adopted[k]
	if !ok {
		return procid.Process{}, false
	}
	running, err := p.Running()
	if err != nil {
		// The lookup failed, not the process: keep tracking it.
		daemonlog.Errorf(k.logContext(), "supervisor: %s: look up adopted pid %d: %v", k, p.PID(), err)
		return p, true
	}
	if !running && s.adoptedUnwatched[k] == p {
		delete(s.adopted, k)
		delete(s.adoptedUnwatched, k)
	}
	return p, running
}

// refusePresent returns ErrPresent when s holds k: a managed entry, or
// a live adopted PID. A dead adopted entry is forgotten here, watched or
// not: the caller is about to give k a new process, so the dead one's
// exit watcher, should it still be on its way, finds it gone and reports
// nothing for a key a new process now holds. The caller holds s.mu.
func (s *Supervisor) refusePresent(k Key) error {
	if _, ok := s.managed[k]; ok {
		return ErrPresent
	}
	if p, ok := s.adoptedRunning(k); ok {
		return fmt.Errorf("adopted pid %d: %w", p.PID(), ErrPresent)
	}
	delete(s.adopted, k)
	delete(s.adoptedUnwatched, k)
	return nil
}

// Spawn registers and starts a managed child. cmd is a prepared
// exec.Cmd (e.g., from tart.Run), then hands the underlying state to
// pexec for lifecycle management.
//
// Spawn refuses a key the supervisor already holds (ErrPresent): a
// spawn never replaces a process, so it can never leave the one it
// would replace running untracked. A caller replacing a process stops
// it first.
//
// Detaching a child from the daemon's session (so it survives the
// daemon's own death) is not done here — it's handled at a higher
// level via a setsid shim for iron-proxy specifically; see
// internal/setsidshim + SpawnIronProxy, which spawns it with
// SpawnBehindShim.
//
// out receives the child's combined stdout and stderr, every run's.
// Spawn owns it from the call: it is closed once, when the spawn's last
// run is over and all its output has been written, or at once when
// Spawn refuses the key.
//
// onUnexpectedExit, if non-nil, fires synchronously once pexec reports
// k's child gone without DisableRestart having been called for it
// first — a real crash, not an expected exit like the graceful VM
// poweroff path in vm.go — and once any orphaned shim child has been
// stopped, which for a shim killed by a signal can take
// adoptedStopGrace plus sigkillGrace. It runs before the backoff delay that
// precedes the next run, so callers can mark cached state stale (e.g.
// StateCache) the moment the process is confirmed down rather than
// waiting for the next watchdog tick. It answers whether the process is
// run again: false ends it for good, as DisableRestart would, for an
// exit the caller knows a restart cannot recover from. A nil handler
// always restarts.
func (s *Supervisor) Spawn(ctx context.Context, k Key, cmd *exec.Cmd, onUnexpectedExit func() (restart bool), out io.WriteCloser) error {
	return s.spawn(ctx, k, cmd, false, onUnexpectedExit, out)
}

// ShimStore is the log store a shim writes its child's output to, and
// the source and project its records carry. Every field is required.
type ShimStore struct {
	Dir, Source, Project string
}

// SpawnBehindShim is Spawn for a cmd that runs the setsid shim, its
// arguments the child's command line: each run waits for the shim to
// start its child and records that child, which Stop then signals. The
// shim writes the child's output to store. The shim's own output is
// only its reports of failures, such as a store it cannot write, so
// each of its lines is an ERROR record under the store's source and
// project.
func (s *Supervisor) SpawnBehindShim(ctx context.Context, k Key, cmd *exec.Cmd, onUnexpectedExit func() (restart bool), store ShimStore) error {
	if store.Dir == "" || store.Source == "" || store.Project == "" {
		return fmt.Errorf("supervisor.SpawnBehindShim(%s): store %+v needs a Dir, a Source and a Project", k, store)
	}
	args := append([]string{cmd.Args[0]}, shimargs.Args(store.Dir, store.Source, store.Project, cmd.Args[1:])...)
	shimmed := &exec.Cmd{Path: cmd.Path, Args: args, Dir: cmd.Dir, Env: cmd.Env}
	return s.spawn(ctx, k, shimmed, true, onUnexpectedExit, daemonlog.LineWriterLevel(slog.LevelError, store.Source, store.Project))
}

func (s *Supervisor) spawn(ctx context.Context, k Key, cmd *exec.Cmd, shim bool, onUnexpectedExit func() (restart bool), out io.WriteCloser) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.refusePresent(k); err != nil {
		closeOut(k, out)
		return fmt.Errorf("supervisor.Spawn(%s): %w", k, err)
	}

	backoff, sleep := NewRestartBackoff().b, restartSleep
	m := &managedRun{shim: shim, out: out, settled: make(chan struct{})}
	m.cfg = pexec.ProcessConfig{
		ID:          k.String(),
		Name:        cmd.Path,
		Args:        argsAfterPath(cmd.Args),
		CWD:         cmd.Dir,
		Environment: envMap(cmd.Env),
		StopSignal:  syscall.SIGTERM,
		StopTimeout: 10 * time.Second,
		LogWriter:   out,
		OnUnexpectedExit: func(_ context.Context, exitCode int) bool {
			// A first run Spawn reported as never spawned is no crash.
			<-m.settled
			if !m.recorded.Load() {
				return false
			}
			if m.shim && exitCode < 0 {
				s.stopOrphanedShimChild(k, m)
			}
			if m.disable.Load() {
				return false // expected exit — do not respawn
			}
			if onUnexpectedExit != nil && !onUnexpectedExit() {
				daemonlog.Infof(k.logContext(), "supervisor: %s: exited unexpectedly (code %d); its exit handler asked for no restart", k, exitCode)
				return false // restart not set: the watcher ends the process
			}
			delay := backoff.next()
			daemonlog.Infof(k.logContext(), "supervisor: %s: exited unexpectedly (code %d); running again in %s", k, exitCode, delay)
			sleep(delay)
			m.restart.Store(true)
			return false // the watcher runs it again
		},
	}
	if err := s.firstRun(ctx, k, m); err != nil {
		return fmt.Errorf("supervisor.Spawn(%s): %w", k, err)
	}
	return nil
}

// firstRun starts m's first run and records it on success. It settles
// the run's exit handler however it returns, a panic included: an
// unsettled handler would block it, and the pexec goroutine running it,
// for good.
func (s *Supervisor) firstRun(ctx context.Context, k Key, m *managedRun) error {
	defer close(m.settled)
	if err := s.startRun(ctx, k, m); err != nil {
		return err
	}
	s.managed[k] = m
	m.recorded.Store(true)
	return nil
}

// lookupProcess is procid.Lookup; a test replaces it.
var lookupProcess = procid.Lookup

// restartSleep is time.Sleep for the restart backoff; a test replaces
// it to hold a backoff open until it has acted during it. Each spawn
// reads it once, as it starts, so a backoff still under way when a
// test ends never reads it while the next test replaces it.
var restartSleep = time.Sleep

// startRun starts a fresh managed process for m, records it, its PID
// and, behind a shim, the shim's child, and watches it. The caller
// holds s.mu, so a Stop never sees a run whose child is not recorded
// yet.
func (s *Supervisor) startRun(ctx context.Context, k Key, m *managedRun) error {
	proc := pexec.NewManagedProcess(m.cfg, zap.NewNop().Sugar())
	// A run that is not watched, its start having failed, is the
	// spawn's last. pexec may still be copying its output, until Wait.
	watched := false
	defer func() {
		if !watched {
			go func() {
				proc.Wait()
				closeOut(k, m.out)
			}()
		}
	}()
	if _, err := s.pm.AddProcess(ctx, proc, true); err != nil {
		return err
	}
	// pexec wrote the command in Start, on this goroutine, and nothing
	// rewrites it: this read does not race. Start succeeded, so the
	// command has a process and UnixPid cannot fail.
	pid, _ := proc.UnixPid()
	// The process is pexec's child and is not reaped before it exits,
	// so the process holding pid now is it, unless it has already exited
	// and been reaped.
	self, err := lookupProcess(pid)
	if errors.Is(err, procid.ErrGone) {
		if m.proc == nil {
			// The first run: Spawn reports it as never spawned.
			m.disable.Store(true)
			s.pm.RemoveProcessByID(m.cfg.ID)
			return fmt.Errorf("pid %d %w; see devm logs --project %s", pid, ErrExitedAtOnce, k.ProjectID)
		}
		// A run again after an exit, exited already: handled as any
		// exit, by its exit handler and watch.
		m.proc, m.pid, m.self, m.child, m.restarting = proc, pid, nil, nil, true
		watched = true
		go s.watch(k, m, proc)
		return nil
	}
	var child *procid.Process
	if m.shim {
		if err == nil {
			child, err = shimChild(proc, pid)
		}
		if err != nil {
			// Stop could not reach this run's child: end the run now.
			m.disable.Store(true)
			if aerr := abandonShim(proc, self); aerr != nil {
				err = fmt.Errorf("%w; ending the shim: %v", err, aerr)
			}
			s.pm.RemoveProcessByID(m.cfg.ID)
			return err
		}
	} else if err != nil {
		// Stop could not tell when this run is gone: end it now.
		m.disable.Store(true)
		if serr := proc.Stop(); serr != nil {
			err = fmt.Errorf("%w; stopping it: %v", err, serr)
		}
		s.pm.RemoveProcessByID(m.cfg.ID)
		return fmt.Errorf("look up pid %d: %w", pid, err)
	}
	m.proc, m.pid, m.self, m.child, m.restarting = proc, pid, &self, child, true
	watched = true
	go s.watch(k, m, proc)
	return nil
}

// shimChild waits for the shim (proc, pid) to start its one child and
// returns the child, or nil when the shim has exited, which it does
// only once its child has exited or failed to start. Its pgrep runs are
// not tied to a caller's context: a lookup cut short would leave a
// child running that nothing records.
func shimChild(proc pexec.ManagedProcess, pid int) (*procid.Process, error) {
	deadline := time.Now().Add(shimChildTimeout)
	for {
		children, err := shimChildren(pid)
		if err != nil {
			return nil, err
		}
		switch len(children) {
		case 0:
		case 1:
			// The shim reaps its child only as it exits itself, so the
			// child holds its PID until then: this is that child.
			child, err := procid.Lookup(children[0])
			if errors.Is(err, procid.ErrGone) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return &child, nil
		default:
			return nil, fmt.Errorf("shim pid %d has %d children, want one: %v", pid, len(children), children)
		}
		if proc.Status() != nil {
			return nil, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("shim pid %d started no child within %s", pid, shimChildTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// shimChildren lists the shim's (pid's) children.
func shimChildren(pid int) ([]int, error) {
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	var exitErr *exec.ExitError
	// pgrep exits 1 when no process matches.
	if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return nil, fmt.Errorf("pgrep -P %d: %w", pid, err)
	}
	var children []int
	for _, f := range strings.Fields(string(out)) {
		child, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("pgrep -P %d: %q: %w", pid, out, err)
		}
		children = append(children, child)
	}
	return children, nil
}

// abandonShim ends a shim whose run failed to start, and its children:
// each child runs in a session of its own, so killing the shim alone
// would leave it running untracked. SIGSTOP (which the shim cannot
// ignore) freezes the shim so it starts no child after the listing.
// The shim ignores SIGTERM, so it is killed outright, before its
// children are stopped: a frozen shim cannot reap them, and
// stopProcess waits out its full grace on a zombie. Once the shim is
// gone, launchd reaps each child as it exits. Each child is looked up
// while the frozen shim still holds it, so its PID is still its own.
//
// The shim is signalled only while it still holds its PID. One that has
// exited reaped its child first, so it has no children to stop; its
// PID, and any children of the process now holding it, are left alone.
// A shim that could not be looked up (the zero Process) is only reaped:
// Signal refuses it.
func abandonShim(proc pexec.ManagedProcess, shim procid.Process) error {
	stopped, err := shim.Signal(syscall.SIGSTOP)
	var children []procid.Process
	if stopped {
		pids, lerr := shimChildren(shim.PID())
		err = lerr
		for _, c := range pids {
			child, lerr := procid.Lookup(c)
			if errors.Is(lerr, procid.ErrGone) {
				continue
			}
			if lerr != nil && err == nil {
				err = lerr
			}
			if lerr == nil {
				children = append(children, child)
			}
		}
		if _, kerr := shim.Signal(syscall.SIGKILL); kerr != nil && err == nil {
			err = kerr
		}
	}
	_ = proc.Stop()
	for _, child := range children {
		if serr := stopProcess(child); serr != nil && err == nil {
			err = serr
		}
	}
	return err
}

// watch waits for pexec to let proc go, its output copied, then runs m
// again if its exit asked for a restart and its restart is not
// disabled, or else closes the spawn's output. Stop disables it, and
// Spawn never replaces a spawn, so a spawn still running again is
// still k's.
func (s *Supervisor) watch(k Key, m *managedRun, proc pexec.ManagedProcess) {
	proc.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	// The run is over, so its child is gone: a shim that exits on its
	// own has reaped it, and one killed by a signal had it stopped by
	// stopOrphanedShimChild. Its PID is free for reuse, and nothing may
	// signal it.
	m.child = nil
	if !m.restart.Swap(false) || m.disable.Load() {
		m.restarting = false
		closeOut(k, m.out)
		return
	}
	if err := s.startRun(context.Background(), k, m); err != nil {
		daemonlog.Errorf(k.logContext(), "supervisor: %s: run again after an unexpected exit: %v; giving up", k, err)
		m.restarting = false
		return
	}
	if m.shim {
		if m.child == nil {
			daemonlog.Infof(k.logContext(), "supervisor: %s: running again as pid %d, its shim child already exited", k, m.pid)
			return
		}
		daemonlog.Infof(k.logContext(), "supervisor: %s: running again as pid %d, shim child pid %d", k, m.pid, m.child.PID())
		return
	}
	daemonlog.Infof(k.logContext(), "supervisor: %s: running again as pid %d", k, m.pid)
}

// closeOut closes a spawn's output. It is called once, when the
// spawn's last run is over and pexec has copied all of its output, or
// when Spawn refuses the key.
func closeOut(k Key, out io.WriteCloser) {
	if err := out.Close(); err != nil {
		daemonlog.Errorf(k.logContext(), "supervisor: %s: close output: %v", k, err)
	}
}

// stopOrphanedShimChild stops the child of m's current run, whose shim
// was killed by a signal. A shim exits on its own only after it has
// reaped its child; a shim killed by a signal leaves its child running
// in a session of its own, untracked once the next run starts. It runs
// from OnUnexpectedExit, as soon as the shim is reaped and before the
// backoff, and stops the child only while it still holds its PID (its
// start time matches). It holds s.mu until the child is gone, so a Stop
// for k waits for that, as a Stop that stops the child itself does: the
// child's ports are free by the time Stop returns. A Stop that already
// stopped the child has cleared it.
func (s *Supervisor) stopOrphanedShimChild(k Key, m *managedRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	child := m.child
	m.child = nil
	if child == nil {
		return
	}
	running, err := child.Running()
	if err != nil {
		daemonlog.Errorf(k.logContext(), "supervisor: %s: look up the killed shim's child pid %d: %v", k, child.PID(), err)
		return
	}
	if !running {
		return
	}
	daemonlog.Errorf(k.logContext(), "supervisor: %s: shim pid %d was killed, but its child pid %d is still running; stopping it", k, m.pid, child.PID())
	if err := stopProcess(*child); err != nil {
		daemonlog.Errorf(k.logContext(), "supervisor: %s: stop the orphaned shim child pid %d: %v", k, child.PID(), err)
	}
}

// Stop signals + waits for graceful shutdown. Removes the entry from
// the registry.
//
// Two disposition classes:
//
//   - Iron-proxy (pexec-managed behind a setsid shim, OR adopted from a
//     prior daemon): a tracked PID exists (the current run's shim child
//     for pexec-managed, the adopted PID for adopted). Signal that PID
//     directly with SIGTERM — do NOT signal the shim. The shim
//     ignores SIGTERM by design so launchd's bootout can't reach
//     iron-proxy through it; the flip side is that we must reach
//     iron-proxy ourselves here. Wait for actual death (ports
//     released before apply-iron-proxy rebinds), escalate to SIGKILL
//     on grace exhaustion. For pexec-managed, the shim exits once
//     iron-proxy dies, and pexec's Stop then reaps it; restart is
//     disabled first so the supervisor does not run it again.
//
//   - VMs / anything without a tracked PID: pexec's own Stop, which
//     signals the direct child.
//
// ESRCH (already dead) is treated as success in both paths.
func (s *Supervisor) Stop(ctx context.Context, k Key) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, adopted := s.adopted[k]
	m, managed := s.managed[k]
	if !adopted && !managed {
		return fmt.Errorf("supervisor.Stop(%s): %w", k, ErrNotFound)
	}
	if adopted {
		// Forgotten only once stopped: one that outlives the stop stays
		// held, so the key is not free for a second process beside it.
		if err := stopProcess(p); err != nil {
			return fmt.Errorf("supervisor.Stop(%s): %w", k, err)
		}
		delete(s.adopted, k)
		delete(s.adoptedUnwatched, k)
	}
	if !managed {
		return nil
	}
	// The spawn is over: its watcher runs it no more.
	m.disable.Store(true)
	s.pm.RemoveProcessByID(k.String())
	var childErr error
	if m.child != nil {
		if childErr = stopProcess(*m.child); childErr == nil {
			m.child = nil
		}
	}
	// The shim is stopped even when its child could not be, or it would
	// run on with nothing recording it.
	var shimErr error
	if !m.procStopped {
		m.procStopped = true
		var gone *pexec.ProcessNotExistsError
		if shimErr = m.proc.Stop(); errors.As(shimErr, &gone) {
			shimErr = nil
		}
	}
	// pexec returns without waiting once it has had to SIGKILL, so
	// whether the run's own process is gone is checked here.
	if m.self != nil {
		if gone, err := waitProcessGone(*m.self, sigkillGrace); err != nil {
			shimErr = errors.Join(shimErr, err)
		} else if !gone {
			shimErr = errors.Join(shimErr, fmt.Errorf("pid %d still running after its stop", m.self.PID()))
		}
	}
	if err := errors.Join(childErr, shimErr); err != nil {
		// Held until a Stop succeeds: the key stays taken while a
		// process of it may still run.
		return fmt.Errorf("supervisor.Stop(%s): %w", k, err)
	}
	delete(s.managed, k)
	return nil
}

// StopProcess stops a process the supervisor does not hold, the way
// Stop stops an adopted one: SIGTERM, then SIGKILL once the grace runs
// out. A process already gone counts as stopped; a PID another process
// holds by then is never signalled.
func StopProcess(p procid.Process) error {
	return stopProcess(p)
}

// DisableRestart marks k's supervised process as expected to exit: the
// next (or currently pending) OnUnexpectedExit callback for this key
// asks for no restart, so the supervisor does not run it again.
// Callers invoke this immediately before triggering an
// expected-but-external exit — e.g. an in-guest `systemctl poweroff`
// that makes `tart run` exit on its own — so that natural exit isn't
// misread as a crash and respawned.
//
// Idempotent and a no-op for unknown or already-stopped keys (nothing
// to gate). A new Spawn for the key starts with restart enabled.
func (s *Supervisor) DisableRestart(k Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.managed[k]; ok {
		m.disable.Store(true)
	}
}

// RestartsOnExit reports whether k's process is one this supervisor
// spawned and runs again when it exits: true while it runs and while it
// is down between runs, false once the supervisor's restart of it
// failed to start, once its exit handler declined a restart, once it
// is stopped, once DisableRestart has been called for it, for an
// adopted process (the supervisor never runs one again; its
// OnAdoptedExit handler may), and for an unknown key.
func (s *Supervisor) RestartsOnExit(k Key) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.adoptedRunning(k); running {
		return false
	}
	m, ok := s.managed[k]
	return ok && m.restarting && !m.disable.Load()
}

// Status reports basic state for `devm status`. Handles both
// pexec-managed and adopted entries; an adopted process that no
// longer holds its PID is not present, and a process spawned for the
// key since is reported instead.
func (s *Supervisor) Status(k Key) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, running := s.adoptedRunning(k); running {
		return State{Present: true, Running: true, PID: p.PID()}
	}
	m, ok := s.managed[k]
	if !ok {
		return State{Present: false}
	}
	if m.proc.Status() != nil {
		return State{Present: true}
	}
	return State{Present: true, Running: true, PID: m.pid}
}

// envMap converts cmd.Env (KEY=VALUE slice) to the map[string]string
// that pexec.ProcessConfig.Environment expects. When cmd.Env is empty,
// the daemon's environment is forwarded — pexec builds the child's
// env solely from this map (no implicit parent inheritance).
func envMap(env []string) map[string]string {
	if len(env) == 0 {
		env = os.Environ()
	}
	m := make(map[string]string, len(env))
	for _, kv := range env {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				m[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return m
}

// argsAfterPath strips the leading binary path from cmd.Args.
// exec.Cmd.Args[0] is the binary; pexec.ProcessConfig.Args wants
// just the remaining arguments.
func argsAfterPath(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	return append([]string(nil), args[1:]...)
}

// backoffState implements exponential restart backoff: base → 2x →
// 4x ... capped. Resets to base if the process stayed up >30s before
// crashing.
type backoffState struct {
	mu        sync.Mutex
	base      time.Duration
	cap       time.Duration
	delay     time.Duration
	lastStart time.Time
}

func newBackoff(base, capDelay time.Duration) *backoffState {
	return &backoffState{base: base, cap: capDelay}
}

// next returns the delay before the next run of a process that exited
// unexpectedly: the base delay after a run that stayed up 30s, else
// double the last delay, up to the cap. The caller sleeps it.
func (b *backoffState) next() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	stableFor := now.Sub(b.lastStart)
	switch {
	case stableFor > 30*time.Second:
		b.delay = b.base
	case b.delay == 0:
		b.delay = b.base
	default:
		b.delay *= 2
		if b.delay > b.cap {
			b.delay = b.cap
		}
	}
	b.lastStart = now.Add(b.delay)
	return b.delay
}
