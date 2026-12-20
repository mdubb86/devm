package mutagen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
)

// ExecFn runs bin with args and env, returning captured stdout/stderr,
// the process exit code, and any error launching or waiting on it. A
// non-zero exitCode is not itself an error (mirrors os/exec's
// ExitError split); err is reserved for failures to start the
// process at all, and for ctx ending first, which kills it.
type ExecFn func(ctx context.Context, bin string, args []string, env []string) (stdout, stderr string, exitCode int, err error)

// CLI wraps the mutagen binary's sync/daemon subcommands via os/exec
// (or an injected ExecFn for tests).
type CLI struct {
	Binary   string
	DataDir  string   // sets MUTAGEN_DATA_DIRECTORY for every invocation
	ExtraEnv []string // additional key=value pairs appended to the exec env
	Exec     ExecFn
	// FlushLimits bounds syncFlush; the zero value is the production limits
	// (FlushStallTimeout, FlushTotalTimeout).
	FlushLimits FlushLimits
	// ControlTimeout bounds SyncCreate, SyncResume, SyncPause and
	// SyncTerminate; zero is SessionControlTimeout.
	ControlTimeout time.Duration
	// ListTimeout bounds SyncList, SyncProgress and DaemonStart's lsof;
	// zero is SessionListTimeout.
	ListTimeout time.Duration
	// SynchronizingTimeout bounds awaitSynchronizing; zero is
	// SessionSynchronizingTimeout.
	SynchronizingTimeout time.Duration
}

// SessionListTimeout is the host's deadline on a `sync list`: an RPC to
// the host's own mutagen daemon, answered in well under a second. A
// daemon that does not answer in a minute is wedged, and a caller that
// holds a project lock must not wait on it for good.
const SessionListTimeout = time.Minute

// SessionControlTimeout is the host's deadline on a session create,
// resume, pause or terminate, past which the mutagen process is killed
// (which is what makes mutagen abandon its dial). Each one connects to
// or disconnects from the guest's agent, which guest root can replace
// with one that never answers; a create also installs the agent in the
// guest first. A healthy one takes seconds; five minutes is well past
// that, and bounds how long a caller holding the project lock waits.
const SessionControlTimeout = 5 * time.Minute

func (c *CLI) listTimeout() time.Duration {
	if c.ListTimeout == 0 {
		return SessionListTimeout
	}
	return c.ListTimeout
}

func (c *CLI) controlTimeout() time.Duration {
	if c.ControlTimeout == 0 {
		return SessionControlTimeout
	}
	return c.ControlTimeout
}

// runControl runs a session control command, killed at the control
// deadline or when ctx ends.
func (c *CLI) runControl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.controlTimeout())
	defer cancel()
	return c.runContext(ctx, args...)
}

// SyncSession is one row from `mutagen sync list`.
//
// Paused and Status are ORTHOGONAL. Paused reflects the user's
// deliberate pause state (mutagen sync pause -> true; sync resume ->
// false); Status is the transport/activity state (watching,
// disconnected, scanning, etc.). A paused session's Status is never
// the string "paused" — it's whatever transport state the session was
// in when it got paused. Any code branching on "is this session
// paused?" MUST key off Paused, not Status.
// Pinned in e2e/test_mutagen_contract_04 + 05.
type SyncSession struct {
	ID     string
	Name   string
	Status string
	Paused bool
	// AlphaPath and BetaPath are the endpoint paths exactly as the
	// session was created with them; mutagen does not resolve symlinks
	// in a local path.
	AlphaPath string
	BetaPath  string
	// BetaHost is the guest the session syncs with: guesthost.For(project)
	// for every session devm creates.
	BetaHost string
	// Labels are the session's labels; every session devm creates
	// carries ProjectLabel and EntityLabel.
	Labels map[string]string
	// Config is the session's synchronization configuration as mutagen
	// reports it: the settings a SessionConfig file sets.
	Config SessionConfig
}

// OSExec is the default ExecFn: a real os/exec invocation.
func OSExec(ctx context.Context, bin string, args []string, env []string) (stdout, stderr string, exitCode int, err error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// A killed process's children may hold its output pipes; stop
	// waiting on them shortly after the kill.
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = env
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return outBuf.String(), errBuf.String(), -1, fmt.Errorf("%s killed: %w", bin, ctxErr)
	}
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			err = runErr
		}
	}
	return outBuf.String(), errBuf.String(), exitCode, err
}

func (c *CLI) execFn() ExecFn {
	if c.Exec != nil {
		return c.Exec
	}
	return OSExec
}

// Env is the environment of every mutagen command but the daemon's.
// MUTAGEN_DISABLE_AUTOSTART=1 makes a command that finds no daemon fail
// rather than start one (mutagen v0.18.1, cmd/mutagen/daemon/connect.go),
// so the only mutagen daemon is the one DaemonStart starts.
func (c *CLI) Env() []string {
	return append(c.daemonEnv(), "MUTAGEN_DISABLE_AUTOSTART=1")
}

// daemonEnv is the environment DaemonStart runs the daemon with.
func (c *CLI) daemonEnv() []string {
	env := os.Environ()
	if c.DataDir != "" {
		env = append(env, "MUTAGEN_DATA_DIRECTORY="+c.DataDir)
	}
	return append(env, c.ExtraEnv...)
}

// exitError is a mutagen invocation that ran and exited non-zero.
type exitError struct {
	Args     []string
	ExitCode int
	Stderr   string
}

func (e *exitError) Error() string {
	return fmt.Sprintf("mutagen %s: exit %d: %s", strings.Join(e.Args, " "), e.ExitCode, strings.TrimSpace(e.Stderr))
}

// run invokes the mutagen binary with args and returns stdout, or an
// error describing a launch failure or non-zero exit (*exitError).
func (c *CLI) run(args ...string) (string, error) {
	return c.runContext(context.Background(), args...)
}

// runContext is run, killed when ctx ends.
func (c *CLI) runContext(ctx context.Context, args ...string) (string, error) {
	return c.runEnv(ctx, c.Env(), args...)
}

// runEnv is runContext with env as the command's environment.
func (c *CLI) runEnv(ctx context.Context, env []string, args ...string) (string, error) {
	stdout, stderr, code, err := c.execFn()(ctx, c.Binary, args, env)
	if err != nil {
		return "", fmt.Errorf("mutagen %s: %w", strings.Join(args, " "), err)
	}
	if code != 0 {
		return "", &exitError{Args: args, ExitCode: code, Stderr: stderr}
	}
	return stdout, nil
}

// prompterRaceReviewedFor is the mutagen version whose Host ordering was
// checked for the race isPrompterNotFound works around.
const prompterRaceReviewedFor = "v0.18.1"

// isPrompterNotFound reports whether err is mutagen v0.18.1's
// "prompter not found" failure. It is a workaround for an upstream race:
// the daemon sends the CLI a new prompter's ID before registering that
// prompter (pkg/service/prompting/server.go, Host: stream.Send precedes
// prompting.RegisterPrompterWithIdentifier), so a session create that
// messages the prompter in that gap fails. The failed create persists
// nothing — the session is saved only after both endpoints connect
// (pkg/synchronization/controller.go, newSession) — so running create
// again is safe.
func isPrompterNotFound(err error) bool {
	var exitErr *exitError
	return errors.As(err, &exitErr) && strings.Contains(exitErr.Stderr, "prompter not found")
}

// SyncCreate creates project's sync session for entity between alpha
// and beta, named SessionName(project, entity) and labelled with both,
// loading configFile for the session's ignore/mode defaults, and returns
// the session identifier mutagen assigns.
//
// For a remote endpoint the mutagen daemon runs the `ssh` it finds in
// MUTAGEN_SSH_PATH, which devm points at the tart-mutagen-ssh shim
// (cmd/tart-mutagen-ssh). The shim turns the ssh argv into `tart exec`
// on the VM, so no ssh client, ~/.ssh/config or sshd is involved. The
// daemon must already be running with that env. sshFlags is passed
// through verbatim as extra argv tokens ahead of alpha/beta, so a caller
// can forward any real mutagen flag (e.g. --watch-mode-beta=force-poll)
// without this wrapper needing to know about it individually.
//
// A create that fails with mutagen's "prompter not found" race (see
// isPrompterNotFound) runs once more; any other failure returns at once.
func (c *CLI) SyncCreate(ctx context.Context, project, entity, alpha, beta, configFile string, sshFlags []string) (string, error) {
	name := SessionName(project, entity)
	args := []string{"sync", "create", "--name", name,
		"--label", ProjectLabel + "=" + project,
		"--label", EntityLabel + "=" + entity,
		"--configuration-file", configFile}
	args = append(args, sshFlags...)
	args = append(args, alpha, beta)
	stdout, err := c.runControl(ctx, args...)
	if isPrompterNotFound(err) {
		daemonlog.Infof(ctx, "mutagen: sync create %s hit the upstream prompter-not-found race; retrying once", name)
		var retryErr error
		stdout, retryErr = c.runControl(ctx, args...)
		if retryErr != nil {
			return "", fmt.Errorf("mutagen sync create %s failed twice: first: %w; retry: %w", name, err, retryErr)
		}
		err = nil
	}
	if err != nil {
		return "", err
	}
	return parseCreateID(stdout)
}

// parseCreateID extracts the session identifier from `sync create`
// output. mutagen prints a \r-updated "Creating session..." progress
// line followed by "Created session <id>" — split on both \r and \n
// since the progress line has no trailing newline of its own.
func parseCreateID(stdout string) (string, error) {
	normalized := strings.ReplaceAll(stdout, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Created session") {
			continue
		}
		fields := strings.Fields(line)
		if id := fields[len(fields)-1]; id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("mutagen: could not parse session id from output: %q", stdout)
}

// syncSessionJSON is the part of one `sync list --template '{{json .}}'`
// row devm reads: mutagen v0.18.1's pkg/api/models/synchronization
// Session, with its Configuration embedded at the top level.
type syncSessionJSON struct {
	Identifier string            `json:"identifier"`
	Name       string            `json:"name"`
	Labels     map[string]string `json:"labels"`
	Status     string            `json:"status"`
	Paused     bool              `json:"paused"`
	Alpha      syncEndpointJSON  `json:"alpha"`
	Beta       syncEndpointJSON  `json:"beta"`
	Mode       string            `json:"mode"`
	ScanMode   string            `json:"scanMode"`
	Ignore     struct {
		Paths []string `json:"paths"`
		VCS   bool     `json:"vcs"`
	} `json:"ignore"`
	Symlink struct {
		Mode string `json:"mode"`
	} `json:"symlink"`
}

type syncEndpointJSON struct {
	Host string `json:"host"`
	Path string `json:"path"`
}

// SyncList returns the sessions `mutagen sync list` selects with the
// label selector (ProjectSelector, EntitySelector), or every session
// when selector is empty. It ends at SessionListTimeout, or with ctx.
func (c *CLI) SyncList(ctx context.Context, selector string) ([]SyncSession, error) {
	args := []string{"sync", "list"}
	if selector != "" {
		args = append(args, "--label-selector", selector)
	}
	ctx, cancel := context.WithTimeout(ctx, c.listTimeout())
	defer cancel()
	stdout, err := c.runContext(ctx, append(args, "--template", "{{json .}}")...)
	if err != nil {
		return nil, err
	}
	var rows []syncSessionJSON
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		return nil, fmt.Errorf("mutagen sync list: parse json: %w", err)
	}
	sessions := make([]SyncSession, 0, len(rows))
	for _, r := range rows {
		var symlinkMode *string
		if r.Symlink.Mode != "" {
			symlinkMode = &r.Symlink.Mode
		}
		sessions = append(sessions, SyncSession{
			ID:        r.Identifier,
			Name:      r.Name,
			Status:    r.Status,
			Paused:    r.Paused,
			AlphaPath: r.Alpha.Path,
			BetaPath:  r.Beta.Path,
			BetaHost:  r.Beta.Host,
			Labels:    r.Labels,
			Config: SessionConfig{
				SyncMode:    r.Mode,
				ScanMode:    r.ScanMode,
				VCSIgnore:   r.Ignore.VCS,
				Ignores:     r.Ignore.Paths,
				SymlinkMode: symlinkMode,
			},
		})
	}
	return sessions, nil
}

// SyncPause pauses session id, ending at SessionControlTimeout or
// with ctx.
func (c *CLI) SyncPause(ctx context.Context, id string) error {
	_, err := c.runControl(ctx, "sync", "pause", id)
	return err
}

// SyncResume resumes a paused or disconnected session id, ending at
// SessionControlTimeout or with ctx.
func (c *CLI) SyncResume(ctx context.Context, id string) error {
	_, err := c.runControl(ctx, "sync", "resume", id)
	return err
}

// SyncTerminate permanently terminates session id, ending at
// SessionControlTimeout or with ctx.
func (c *CLI) SyncTerminate(ctx context.Context, id string) error {
	_, err := c.runControl(ctx, "sync", "terminate", id)
	return err
}

// StartFn starts bin with args and env and returns once it has
// started, without waiting for it to exit.
type StartFn func(bin string, args []string, env []string) error

// daemonLockWait is how long DaemonStart waits for the daemon it
// started to take its lock. Tests shorten it.
var daemonLockWait = 5 * time.Second

// DaemonStart starts the mutagen daemon with start, as `mutagen daemon
// run` in the daemon's environment, and returns its PID.
//
// The mutagen daemon holds a flock on DataDir/daemon/daemon.lock for
// single-instance enforcement; DaemonStart resolves the daemon's PID
// as whichever process holds that lock open, via `lsof -t`. A `daemon
// run` that finds the lock held exits, so against a running daemon
// DaemonStart returns that daemon's PID.
func (c *CLI) DaemonStart(start StartFn) (int, error) {
	if c.DataDir == "" {
		return 0, errors.New("DaemonStart requires DataDir to locate the daemon lock file")
	}
	if err := start(c.Binary, []string{"daemon", "run"}, c.daemonEnv()); err != nil {
		return 0, fmt.Errorf("mutagen daemon run: %w", err)
	}
	// start returns before the daemon has taken its lock, and nothing
	// signals when it has: poll, bounded, and fail if it never does.
	lockPath := filepath.Join(c.DataDir, "daemon", "daemon.lock")
	deadline := time.Now().Add(daemonLockWait)
	for {
		pid, err := c.lockHolder(lockPath)
		if err == nil {
			return pid, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("no process holds %s %s after mutagen daemon run started: %w", lockPath, daemonLockWait, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// lockHolder returns the PID of the process holding lockPath open.
func (c *CLI) lockHolder(lockPath string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.listTimeout())
	defer cancel()
	stdout, stderr, code, err := c.execFn()(ctx, "lsof", []string{"-t", lockPath}, c.Env())
	if err != nil {
		return 0, fmt.Errorf("lsof: %w", err)
	}
	if code != 0 {
		return 0, fmt.Errorf("lsof: exit %d: %s", code, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return 0, errors.New("lsof: no holder found")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, fmt.Errorf("lsof: parse pid %q: %w", fields[0], err)
	}
	return pid, nil
}
