package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/setsidshim"
	"github.com/mdubb86/devm/internal/setsidshim/shimargs"
	"github.com/mdubb86/devm/internal/supervisor"
)

// mutagenEnsureFn is the test-injection seam for mutagen.Ensure.
var mutagenEnsureFn = mutagen.Ensure

// mutagenDaemonStartFn is the test-injection seam for
// (*mutagen.CLI).DaemonStart — production always delegates to the real
// CLI method, which runs `mutagen daemon run` with start and resolves
// the resulting PID via lsof on the data dir's daemon.lock.
var mutagenDaemonStartFn = func(cli *mutagen.CLI, start mutagen.StartFn) (int, error) {
	return cli.DaemonStart(start)
}

// startDetachedFn is the test-injection seam for startDetached.
var startDetachedFn = startDetached

// mutagenLogStore is the log store the mutagen daemon's output goes to.
func mutagenLogStore(cfg identity.Config) string {
	return filepath.Join(cfg.LogStoreRoot(), "mutagen")
}

// mutagenShimStart starts the mutagen daemon behind the setsid shim at
// shim, which writes the daemon's output to the log store at store.
// The shim's own output is only its reports of failures, such as a
// store it cannot write, so each of its lines is an ERROR record under
// source mutagen.
func mutagenShimStart(shim, store string) mutagen.StartFn {
	return func(bin string, args []string, env []string) error {
		cmd := exec.Command(shim, shimargs.Args(store, daemonlog.SourceMutagen, "", append([]string{bin}, args...))...)
		cmd.Env = env
		return startDetachedFn(cmd, daemonlog.LineWriterLevel(slog.LevelError, daemonlog.SourceMutagen, ""))
	}
}

// startDetached starts cmd in a session of its own, so it outlives the
// devm daemon, with stdin and stdout on /dev/null and stderr written to
// stderr, which it closes once cmd has exited. It returns once cmd has
// started; a goroutine waits on cmd so it does not linger as a zombie
// while the devm daemon runs. Once the devm daemon is gone, cmd's
// writes to stderr fail with EPIPE; the shim ignores SIGPIPE for that.
func startDetached(cmd *exec.Cmd, stderr io.WriteCloser) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stderr.Close()
		return err
	}
	go func() {
		err := cmd.Wait()
		_ = stderr.Close()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			daemonlog.Errorf(context.Background(), "mutagen: wait for %s pid=%d: %v", cmd.Path, cmd.Process.Pid, err)
			return
		}
		daemonlog.Infof(context.Background(), "mutagen: %s pid=%d exited: %s", cmd.Path, cmd.Process.Pid, cmd.ProcessState)
	}()
	return nil
}

// mutagenLockExec runs mutagenLockPID's lsof. Test-injection seam.
var mutagenLockExec mutagen.ExecFn = mutagen.OSExec

// mutagenLockPID resolves the PID currently holding dataDir's
// daemon.lock via lsof, independent of any particular *mutagen.CLI
// instance — AdoptMutagenDaemon needs this before it has decided
// whether the running daemon's binary is even worth reusing. Returns
// (0, nil) when no process holds the lock (the normal "nothing
// running yet" case). Test-injection seam.
var mutagenLockPID = func(dataDir string) (int, error) {
	lockPath := filepath.Join(dataDir, "daemon", "daemon.lock")
	stdout, stderr, code, err := mutagenLockExec(context.Background(), "lsof", []string{"-t", lockPath}, os.Environ())
	if err != nil {
		return 0, fmt.Errorf("lsof %s: %w", lockPath, err)
	}
	switch code {
	case 0:
	case 1:
		// lsof's exit when nothing holds the file.
		return 0, nil
	default:
		// Anything else, a signal's -1 included, says nothing about
		// the holder: `devm uninstall` would delete a data dir a
		// running daemon still holds.
		return 0, fmt.Errorf("lsof %s: exit %d: %s", lockPath, code, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return 0, nil
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, fmt.Errorf("lsof %s: parse pid %q: %w", lockPath, fields[0], err)
	}
	return pid, nil
}

// mutagenBinarySha reads the sidecar sha mutagen.Ensure wrote next to
// the currently-extracted binary. Comparing this against
// mutagen.EmbeddedSha256() tells AdoptMutagenDaemon whether an
// already-running daemon was launched from the binary this build
// ships, or a stale one from before a devm upgrade. Test-injection
// seam.
var mutagenBinarySha = func(cfg identity.Config) (string, error) {
	sidecar := filepath.Join(cfg.RuntimeDir(), "bin", "mutagen.sha256")
	b, err := os.ReadFile(sidecar)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// mutagenSessionsDir is where per-project generated sync config yaml
// files live (see internal/mutagen.ConfigFilePath).
func mutagenSessionsDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "mutagen", "sessions")
}

// mutagenDataDir is MUTAGEN_DATA_DIRECTORY for devm's mutagen daemon —
// isolated per identity (prod vs e2e) same as every other runtime-dir
// subtree.
func mutagenDataDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "mutagen", "data")
}

// NewMutagenCLI is the ONLY authorized way to construct a mutagen.CLI
// anywhere in devm — daemon-side and orchestrator-side both. Locked
// down by TestMutagenCLIConstructionGoesThroughFactory in
// mutagen_factory_conformance_test.go.
//
// The reason for centralization: the daemon DaemonStart starts
// inherits its env. A daemon started without MUTAGEN_SSH_PATH has an SSH
// transport that falls through to the system ssh client, and every later
// sync create fails on hostname resolution because the guest is only
// reachable via the tart-mutagen-ssh shim (see cmd/tart-mutagen-ssh).
// Every other command must reach this identity's daemon (the data dir)
// and never start one (the CLI disables mutagen's autostart). Making
// this a factory means the shim env, the data dir, and the exec function
// are set together — a caller cannot forget one.
//
// exec may be nil; the CLI falls back to mutagen.OSExec.
func NewMutagenCLI(cfg identity.Config, bin string, exec mutagen.ExecFn) *mutagen.CLI {
	return &mutagen.CLI{
		Binary:   bin,
		DataDir:  mutagenDataDir(cfg),
		Exec:     exec,
		ExtraEnv: []string{"MUTAGEN_SSH_PATH=" + MutagenSSHDir(cfg)},
	}
}

// MutagenLockPIDForWatchdog exposes mutagenLockPID to the watchdog
// package's mutagen check, which observes the daemon's PID directly
// off the lock file rather than through a *mutagen.CLI instance.
func MutagenLockPIDForWatchdog(dataDir string) (int, error) {
	return mutagenLockPID(dataDir)
}

// MutagenDataDirForWatchdog exposes mutagenDataDir to the watchdog
// package's mutagen check.
func MutagenDataDirForWatchdog(cfg identity.Config) string {
	return mutagenDataDir(cfg)
}

// mutagenStopPhaseFn is the test-injection seam for the flush+pause
// step stopVM runs (before gracefulStopVM) against the project's
// mutagen sessions. Production always extracts the real embedded
// binary and calls StopPhase; tests substitute a fake to verify
// sequencing without a live mutagen daemon.
var mutagenStopPhaseFn = func(ctx context.Context, cfg identity.Config, projectID string, vmRunning bool) error {
	mutagenBin, err := mutagenEnsureFn(cfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("mutagen: extract binary: %w", err)
	}
	return StopPhase(ctx, NewMutagenCLI(cfg, mutagenBin, mutagen.OSExec), projectID, vmRunning)
}

// SpawnMutagen extracts the embedded mutagen binary, starts its daemon
// behind the setsid shim with a data directory scoped under
// cfg.RuntimeDir(), and adopts the resulting PID under
// supervisor.RoleMutagen. The shim writes the daemon's output to the
// mutagen log store; the daemon and the shim outlive the devm daemon.
//
// The daemon's outbound sessions transport via MUTAGEN_SSH_PATH, which
// points at the tart-mutagen-ssh shim (see cmd/tart-mutagen-ssh) instead
// of the system ssh client. The shim dispatches through `tart exec`, so
// the daemon has no sshd dependency and never touches ~/.ssh/config.
//
// cache, when non-nil, is stamped with the new daemon PID immediately —
// per-project MutagenHealth stays whatever the last watchdog tick (or
// an OnUnexpectedExit callback) observed; a fresh PID alone doesn't
// prove any given project's sync is healthy.
func SpawnMutagen(ctx context.Context, cfg identity.Config, sup *supervisor.Supervisor, cache *StateCache) error {
	dataDir := mutagenDataDir(cfg)
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return fmt.Errorf("mutagen: data dir %s: %w", dataDir, err)
	}

	bin, err := mutagenEnsureFn(cfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("mutagen: extract binary: %w", err)
	}

	shim, err := setsidshim.Ensure(cfg.RuntimeDir())
	if err != nil {
		return fmt.Errorf("mutagen: locate setsid shim: %w", err)
	}

	cli := NewMutagenCLI(cfg, bin, nil)

	pid, err := mutagenDaemonStartFn(cli, mutagenShimStart(shim, mutagenLogStore(cfg)))
	if err != nil {
		return fmt.Errorf("mutagen: start daemon: %w", err)
	}

	// A daemon that exits right after it started is a failed start.
	if err := adoptMutagenDaemonPID(sup, pid); err != nil {
		return fmt.Errorf("mutagen: started daemon: %w", err)
	}
	daemonlog.Infof(ctx, "mutagen: adopted daemon pid=%d bin=%s data=%s", pid, bin, dataDir)
	if cache != nil {
		cache.SetMutagenDaemonPID(pid)
	}
	return nil
}

// AdoptMutagenDaemon is called on devm daemon start. A mutagen daemon
// already running against cfg's data dir is adopted, stopped and
// replaced by one SpawnMutagen starts, whatever binary it runs, so the
// daemon always runs with this build's binary and environment; its
// sessions persist in the data dir and resume. If none is running,
// SpawnMutagen starts one.
func AdoptMutagenDaemon(ctx context.Context, cfg identity.Config, sup *supervisor.Supervisor, cache *StateCache) error {
	dataDir := mutagenDataDir(cfg)
	pid, err := mutagenLockPID(dataDir)
	if err != nil {
		return fmt.Errorf("mutagen: check running daemon: %w", err)
	}
	if pid == 0 {
		return SpawnMutagen(ctx, cfg, sup, cache)
	}

	key := supervisor.Key{Role: supervisor.RoleMutagen}

	// Always stop-and-respawn any adopted daemon: mutagen sessions persist
	// in DataDir across daemon restarts (mutagen resumes them on next
	// start), and this guarantees the daemon inherits the current build's
	// full env — including MUTAGEN_SSH_PATH (points at the tart-mutagen-ssh
	// shim) and MUTAGEN_DATA_DIRECTORY. A stale env from a previous devm
	// build would silently break the sync transport in ways that only
	// surface at the first sync create.
	//
	// A daemon that exited after lsof saw it leaves nothing to stop.
	switch err := adoptMutagenDaemonPID(sup, pid); {
	case errors.Is(err, procid.ErrGone):
		daemonlog.Infof(ctx, "mutagen: existing daemon pid=%d exited before it was adopted; starting one", pid)
		return SpawnMutagen(ctx, cfg, sup, cache)
	case err != nil:
		return fmt.Errorf("mutagen: existing daemon: %w", err)
	}
	if err := sup.Stop(ctx, key); err != nil {
		return fmt.Errorf("mutagen: stop existing daemon pid %d: %w", pid, err)
	}
	daemonlog.Infof(ctx, "mutagen: stopped existing daemon pid=%d, respawning with current env", pid)
	return SpawnMutagen(ctx, cfg, sup, cache)
}

// adoptMutagenDaemonPID adopts the mutagen daemon running as pid, which
// its caller has just found: it looks the process up and adopts it,
// returning procid.ErrGone when it exited before either step.
func adoptMutagenDaemonPID(sup *supervisor.Supervisor, pid int) error {
	p, err := procid.Lookup(pid)
	if err != nil {
		return err
	}
	return sup.Adopt(supervisor.Key{Role: supervisor.RoleMutagen}, p)
}

// StopMutagenDaemonByLock stops whatever process holds cfg's mutagen
// daemon lock (SIGTERM, then SIGKILL once the grace runs out), for a
// caller with no supervisor: `devm uninstall`, which is about to delete
// the data dir. A daemon left running there keeps its lock on the
// deleted file, so the next install's daemon starts alongside it, and
// when the old one exits it unlinks the daemon.sock the new one serves
// on, leaving the new daemon unreachable. No holder is not an error.
func StopMutagenDaemonByLock(cfg identity.Config) error {
	pid, err := mutagenLockPID(mutagenDataDir(cfg))
	if err != nil {
		return fmt.Errorf("mutagen: find daemon: %w", err)
	}
	if pid == 0 {
		return nil
	}
	p, err := procid.Lookup(pid)
	if errors.Is(err, procid.ErrGone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("mutagen: look up daemon pid %d: %w", pid, err)
	}
	if err := supervisor.StopProcess(p); err != nil {
		return fmt.Errorf("mutagen: stop daemon pid %d: %w", pid, err)
	}
	return nil
}

// StopMutagen stops the mutagen daemon supervised under
// supervisor.RoleMutagen (SIGTERM, 10s grace, then SIGKILL).
func StopMutagen(sup *supervisor.Supervisor) error {
	return sup.Stop(context.Background(), supervisor.Key{Role: supervisor.RoleMutagen})
}
