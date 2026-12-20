package installer

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

// The service's stop waits past the API server's shutdown grace, so a
// request the server abandons at the grace is logged before the process
// exits.
func TestKardianosStop_OutwaitsTheServerShutdownGrace(t *testing.T) {
	cancelled := make(chan struct{})
	p := &kardianosProgram{cancel: func() { close(cancelled) }, done: make(chan error, 1)}
	var returned atomic.Bool
	go func() {
		<-cancelled
		time.Sleep(operator.ShutdownGrace + 500*time.Millisecond)
		returned.Store(true)
		p.done <- nil
	}()
	require.NoError(t, p.Stop(nil))
	assert.True(t, returned.Load(), "Stop returned before RunService did")
}

// fakeHealth answers /health once it has been asked failFor times.
type fakeHealth struct {
	asked, failFor int
}

func (f *fakeHealth) Health(context.Context) error {
	f.asked++
	if f.asked <= f.failFor {
		return errors.New("dial unix devm.sock: connect: connection refused")
	}
	return nil
}

// `devm service restart` returns once the new daemon answers /health,
// not when launchd has merely started it.
func TestWaitDaemonServing_ReturnsOnceTheDaemonAnswers(t *testing.T) {
	h := &fakeHealth{failFor: 3}
	require.NoError(t, waitDaemonServing(context.Background(), identity.Prod, h, 5*time.Second, time.Millisecond))
	assert.Equal(t, 4, h.asked)
}

// A daemon that never answers fails the restart, bounded, naming why.
func TestWaitDaemonServing_FailsAtTheTimeout(t *testing.T) {
	h := &fakeHealth{failFor: 1 << 30}
	start := time.Now()
	err := waitDaemonServing(context.Background(), identity.Prod, h, 50*time.Millisecond, time.Millisecond)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Contains(t, err.Error(), "did not answer /health within 50ms")
	assert.Contains(t, err.Error(), "connection refused")
}

// The restart command waits on the daemon after the launchctl restart.
func TestServiceRestartCmd_WaitsForTheDaemon(t *testing.T) {
	orig := restartServiceFn
	t.Cleanup(func() { restartServiceFn = orig })
	restarted := false
	restartServiceFn = func() error { restarted = true; return nil }
	noDaemonHome(t) // no daemon socket here: it never answers

	origTimeout := restartServeTimeout
	t.Cleanup(func() { restartServeTimeout = origTimeout })
	restartServeTimeout = 100 * time.Millisecond

	cmd := newServiceRestartCmd(identity.Prod)
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	assert.True(t, restarted)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not answer /health")
}

// noDaemonHome points HOME at a runtime dir with no daemon socket.
func noDaemonHome(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-refuse-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
}

// busyHandler answers GET /project/busy as the daemon does when
// starting and stopping, each sorted, are the projects whose start and
// whose stop runs.
func busyHandler(t *testing.T, starting, stopping []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		body, err := protojson.Marshal(&hostv1.ProjectsBusyResponse{Starting: starting, Stopping: stopping})
		require.NoError(t, err)
		_, _ = w.Write(body)
	}
}

// serveBusy runs a daemon on the prod socket under a temp HOME whose
// /project/busy is h.
func serveBusy(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	noDaemonHome(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/project/busy", h)
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// The refusal names the first of the running starts, which the daemon
// lists sorted.
func TestRefuseIfBusyRunning(t *testing.T) {
	serveBusy(t, busyHandler(t, []string{"alpha", "zeta"}, nil))
	err := refuseIfBusy(context.Background(), identity.Prod)
	require.Error(t, err)
	assert.Equal(t, "a start is running for alpha; wait for it to finish or run `devm stop` in that project, then retry", err.Error())
}

// A running stop or teardown refuses too: the daemon runs it, and a
// restart would cut it short. A start is named first.
func TestRefuseIfBusyStopRunning(t *testing.T) {
	serveBusy(t, busyHandler(t, nil, []string{"beta", "gamma"}))
	err := refuseIfBusy(context.Background(), identity.Prod)
	require.Error(t, err)
	assert.Equal(t, "a stop or teardown is running for beta; wait for it to finish, then retry", err.Error())

	serveBusy(t, busyHandler(t, []string{"alpha"}, []string{"beta"}))
	err = refuseIfBusy(context.Background(), identity.Prod)
	require.Error(t, err)
	assert.Equal(t, "a start is running for alpha; wait for it to finish or run `devm stop` in that project, then retry", err.Error())
}

func TestRefuseIfBusyNone(t *testing.T) {
	serveBusy(t, busyHandler(t, nil, nil))
	require.NoError(t, refuseIfBusy(context.Background(), identity.Prod))
}

// With no daemon nothing can be starting: no socket, or a socket
// nothing listens on.
func TestRefuseIfBusyDaemonDown(t *testing.T) {
	t.Run("no socket", func(t *testing.T) {
		noDaemonHome(t)
		require.NoError(t, refuseIfBusy(context.Background(), identity.Prod))
	})
	t.Run("nothing listening", func(t *testing.T) {
		noDaemonHome(t)
		ln, err := net.Listen("unix", identity.Prod.SocketPath())
		require.NoError(t, err)
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		require.NoError(t, ln.Close())
		require.FileExists(t, identity.Prod.SocketPath())
		require.NoError(t, refuseIfBusy(context.Background(), identity.Prod))
	})
}

// A daemon that answers but cannot report its starts stops the caller.
func TestRefuseIfBusyOtherErrorFails(t *testing.T) {
	serveBusy(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	err := refuseIfBusy(context.Background(), identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
}

func TestServiceRestartCmd_RefusesWhileAStartRuns(t *testing.T) {
	serveBusy(t, busyHandler(t, []string{"p"}, nil))
	orig := restartServiceFn
	t.Cleanup(func() { restartServiceFn = orig })
	restartServiceFn = func() error { panic("restarted the daemon during a start") }

	cmd := newServiceRestartCmd(identity.Prod)
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Equal(t, "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry", err.Error())
}

func TestServiceStopCmd_RefusesWhileAStartRuns(t *testing.T) {
	serveBusy(t, busyHandler(t, []string{"p"}, nil))
	orig := stopServiceFn
	t.Cleanup(func() { stopServiceFn = orig })
	stopServiceFn = func() error { panic("stopped the daemon during a start") }

	cmd := newServiceStopCmd(identity.Prod)
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Equal(t, "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry", err.Error())
}

func TestServiceStopCmd_StopsWithNoStartRunning(t *testing.T) {
	serveBusy(t, busyHandler(t, nil, nil))
	orig := stopServiceFn
	t.Cleanup(func() { stopServiceFn = orig })
	stopped := false
	stopServiceFn = func() error { stopped = true; return nil }

	cmd := newServiceStopCmd(identity.Prod)
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))
	assert.True(t, stopped)
}

// `devm install` restarts the daemon, so it refuses during a start; a
// Homebrew upgrade runs it from the cask's postflight.
func TestInstallCmd_RefusesWhileAStartRuns(t *testing.T) {
	serveBusy(t, busyHandler(t, []string{"p"}, nil))
	orig := installFlowFn
	t.Cleanup(func() { installFlowFn = orig })
	installFlowFn = func(context.Context, identity.Config, wire.Build) error { panic("installed during a start") }

	cmd := newInstallCmd(identity.Prod, wire.Build{})
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Equal(t, "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry", err.Error())
}

// `devm install` refuses during a stop or teardown too: the daemon
// runs it, and the install restarts the daemon.
func TestInstallCmd_RefusesWhileAStopRuns(t *testing.T) {
	serveBusy(t, busyHandler(t, nil, []string{"p"}))
	orig := installFlowFn
	t.Cleanup(func() { installFlowFn = orig })
	installFlowFn = func(context.Context, identity.Config, wire.Build) error { panic("installed during a stop") }

	cmd := newInstallCmd(identity.Prod, wire.Build{})
	cmd.SetContext(context.Background())
	err := cmd.RunE(cmd, nil)
	require.Error(t, err)
	assert.Equal(t, "a stop or teardown is running for p; wait for it to finish, then retry", err.Error())
}

func TestInstallCmd_InstallsWhenNoStartRuns(t *testing.T) {
	serveBusy(t, busyHandler(t, nil, nil))
	orig := installFlowFn
	t.Cleanup(func() { installFlowFn = orig })
	installed := false
	installFlowFn = func(context.Context, identity.Config, wire.Build) error { installed = true; return nil }

	cmd := newInstallCmd(identity.Prod, wire.Build{})
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.RunE(cmd, nil))
	assert.True(t, installed)
}
