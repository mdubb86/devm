package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// Server is the HTTP API the devm service exposes over a Unix
// domain socket: the CLI's and the menu app's routes.
type Server struct {
	socketPath string
	mux        *http.ServeMux
	// patterns are the routes NewServer registered, in order: the
	// source TestServerRoutes_AreTheOneList checks the route table by.
	patterns []string
	// build is the daemon's build identity, which /version and
	// /handshake report.
	build wire.Build
	// proxy is the operator's browser proxy: each running project's
	// :80 and :443 listeners.
	proxy *operatorProxy
	// listeners is the operator's check of its browser listeners.
	listeners *operatorListenerCheck
	// hostClient reaches the daemon's host API (hostService).
	hostClient hostv1.HostServiceClient
	// view is the operator's view of the host, kept from hostClient's
	// Watch stream.
	view *operatorView
	// addresses hands out each project's address for its start and
	// reconcile, and releases it once the view reports it unbound.
	addresses *addressKeeper
	// sshConfig keeps devm's ssh_config from the view.
	sshConfig *operatorSSHConfig
	// done is closed when the server stops, ending requests held open
	// (handleCommand) that Shutdown would otherwise wait for.
	done     chan struct{}
	doneOnce sync.Once
	// flight counts the requests in flight by path; see track.
	flightMu sync.Mutex
	flight   map[string]int
}

// NewServer constructs a Server. socketPath should be SocketPath()
// in production; tests pass a temp path. build is the daemon's build
// identity, which /version and /handshake report; proxy is the
// operator's browser proxy. Every route the socket serves is
// registered here.
func NewServer(socketPath string, build wire.Build, proxy *operatorProxy) *Server {
	s := &Server{
		socketPath: socketPath,
		build:      build,
		proxy:      proxy,
		mux:        http.NewServeMux(),
		done:       make(chan struct{}),
		flight:     map[string]int{},
	}
	for _, rt := range []struct {
		pattern string
		handler http.HandlerFunc
	}{
		{"/health", s.handleHealth},
		{"/handshake", s.handleHandshake},
		{"/routes", s.handleRoutes},
		{"/status/all", s.handleStatusAll},
		{"/project/start", s.handleStart},
		{"/project/start/cancel", s.handleStartCancel},
		{"/project/busy", s.handleProjectsBusy},
		{"/project/resolve", s.handleResolveProject},
		{"/project/attach", s.handleAttachProject},
		{"/project/stop", s.handleStop},
		{"/project/stop/preview", s.handleStopPreview},
		{"/project/stop/cancel", s.handleStopCancel},
		{"/project/reconcile", s.handleReconcileProject},
		{"/project/status", s.handleProjectStatus},
		{"/project/secret/set", s.handleSecretSet},
		{"/project/secret/get", s.handleSecretGet},
		{"/project/secret/list", s.handleSecretList},
		{"/project/secret/delete", s.handleSecretDelete},
		{"/project/volumes", s.handleVolumeList},
		{"/project/volumes/rm", s.handleVolumeRemove},
		{"/project/validate", s.handleValidateProject},
		{"/project/run", s.handleRunFunction},
		{"/project/passthrough/open", s.handlePassthroughOpen},
		{"/project/passthrough/pending", s.handlePassthroughPending},
		{"/project/passthrough/approve", s.handlePassthroughApprove},
		{"/project/passthrough/deny", s.handlePassthroughDeny},
		{"/project/passthrough/close", s.handlePassthroughClose},
		{"/project/egress-status", s.handleEgressStatus},
		{"/project/denials", s.handleDenials},
		{"/project/approve/review", s.handleApproveReview},
		{"/project/approve", s.handleApprove},
		{"/project/propose", s.handlePropose},
		{"/project/vm-status", s.handleVMStatus},
		{"/project/snapshot/create", s.handleSnapshotCreate},
		{"/project/snapshot/restore", s.handleSnapshotRestore},
		{"/project/snapshot/list", s.handleSnapshotList},
		{"/project/snapshot/prune", s.handleSnapshotPrune},
		{"/project/snapshot/show", s.handleSnapshotShow},
		{"/project/snapshot/clear", s.handleSnapshotClear},
		{"/env/ssh-auth-sock", s.handleSetSSHAuthSock},
		{"/purge/plan", s.handlePurgePlan},
		{"/purge", s.handlePurge},
		{"/recipes/list", s.handleRecipesList},
		{"/recipes/search", s.handleRecipesSearch},
		{"/recipes/get", s.handleRecipesGet},
		{"/recipes/asset/ls", s.handleRecipesAssetList},
		{"/recipes/asset/get", s.handleRecipesAssetGet},
		{"/recipes/sync", s.handleRecipesSync},
		{"/recipes/status", s.handleRecipesStatus},
		{"/version", s.handleVersion},
	} {
		s.mux.HandleFunc(rt.pattern, rt.handler)
		// Recorded here, beside the registration, so the route-table
		// test reads exactly what the mux serves.
		s.patterns = append(s.patterns, rt.pattern)
	}
	return s
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(s.build)
}

// listenAndServe binds the Unix socket and serves until ctx is
// cancelled. It is the daemon's server: on cancel it waits up to
// ShutdownGrace for the requests in flight, and logs it as an error
// when any are still running.
func (s *Server) listenAndServe(ctx context.Context) error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	grace := ShutdownGrace
	return s.serve(ctx, ln, &grace)
}

// Listen binds the Unix socket, removing any stale socket file first,
// and enforces 0600 perms. Once it returns, connections to the socket
// are queued until listenAndServe or ServeForTest accepts them. The
// socket file alone is not that signal: it appears at bind, before the
// listen that makes connects succeed.
func (s *Server) Listen() (net.Listener, error) {
	// Clean up any stale socket from a prior process that didn't
	// shut down cleanly. A "left behind" socket file blocks bind.
	_ = os.Remove(s.socketPath)

	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", s.socketPath, err)
	}
	if err := os.Chmod(s.socketPath, 0600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod %s: %w", s.socketPath, err)
	}
	daemonlog.Infof(context.Background(), "operator: listening on %s", s.socketPath)
	return ln, nil
}

// ShutdownGrace is how long the daemon's server waits, once told to
// stop, for the requests in flight to finish. The service's stop
// (cmd/devm) waits longer than this, so an abandoned request is logged
// before the process exits.
const ShutdownGrace = 5 * time.Second

// TestHandlerWait bounds how long ServeForTest waits, at the end of a
// test, for the handlers still running.
const TestHandlerWait = 10 * time.Second

// TestingT is the part of a test ServeForTest and UseHostForTest use;
// *testing.T has it.
type TestingT interface {
	Helper()
	Cleanup(func())
	Errorf(format string, args ...any)
}

// ServeForTest serves s on ln, from Listen, for test t: the one way a
// test serves the API. It stops at the test's end, or earlier when the
// returned stop is called (once; later calls do nothing), and waits up
// to TestHandlerWait for the requests in flight, so no handler outlives
// the test and the HOME it set. A handler still running then fails t,
// naming its path, and is left behind, so a stuck handler cannot hang
// the package.
func (s *Server) ServeForTest(t TestingT, ln net.Listener) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- s.serve(ctx, ln, nil) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-served:
				if err != nil {
					t.Errorf("operator test server: %v", err)
				}
			case <-time.After(TestHandlerWait):
				t.Errorf("operator test server: handlers still running %s after the test ended: %v", TestHandlerWait, s.inFlight())
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// track counts the requests in flight by path, so a shutdown can name
// the handlers it waits on or abandons.
func (s *Server) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		s.flightMu.Lock()
		s.flight[path]++
		s.flightMu.Unlock()
		defer func() {
			s.flightMu.Lock()
			if s.flight[path]--; s.flight[path] == 0 {
				delete(s.flight, path)
			}
			s.flightMu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// inFlight lists the paths of the requests in flight, sorted.
func (s *Server) inFlight() []string {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	paths := make([]string, 0, len(s.flight))
	for p := range s.flight {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// serve serves on ln until ctx is cancelled, then removes the socket
// file and waits for the requests in flight: up to grace, or with no
// limit when grace is nil.
func (s *Server) serve(ctx context.Context, ln net.Listener, grace *time.Duration) error {
	server := &http.Server{Handler: s.track(s.mux), ErrorLog: route.NewErrorLog("operator", "")}

	// Shutdown on ctx done.
	shutDown := make(chan struct{})
	go func() {
		defer close(shutDown)
		<-ctx.Done()
		s.doneOnce.Do(func() { close(s.done) })
		shutdownCtx := context.Background()
		if grace != nil {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(shutdownCtx, *grace)
			defer cancel()
		}
		if err := server.Shutdown(shutdownCtx); err != nil {
			daemonlog.Errorf(ctx, "operator: shutdown: %v; requests still running are abandoned: %v", err, s.inFlight())
		}
		_ = os.Remove(s.socketPath)
	}()

	if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	// Serve returns as soon as Shutdown starts; Shutdown returns once the
	// requests in flight have finished.
	<-shutDown
	return nil
}
