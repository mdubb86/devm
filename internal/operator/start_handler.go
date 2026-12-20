package operator

import (
	"context"
	"errors"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// handleStart serves POST /project/start: it starts the project through
// the host API and relays the start's events to the CLI, one JSON
// StartEvent per line, the last carrying the result. The relay to the
// CLI ends when the CLI goes away; only CancelStart stops the start.
// The start is given the project's address, allocated first, and the
// project counts as having an operation in flight until the host
// reports the start's result: the operator reads the host's stream to
// that result on a context the CLI going away does not end.
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	const route = "project/start"
	var d *startDrain
	defer func() {
		if d != nil {
			d.finish(s, route)
		}
	}()
	relayHostStream(s, w, r, route,
		func() *hostv1.StartProjectRequest { return &hostv1.StartProjectRequest{} },
		func(ctx context.Context, req *hostv1.StartProjectRequest) (func() (*hostv1.StartEvent, error), error) {
			ip, end, err := s.addresses.begin(req.GetProject())
			var invalid *operatorBadRequest
			switch {
			case errors.As(err, &invalid):
				// Answered as the host answers an invalid name.
				refusal := status.Error(codes.InvalidArgument, invalid.Error())
				return func() (*hostv1.StartEvent, error) { return nil, refusal }, nil
			case err != nil:
				return startAllocationFailed(ctx, req.GetProject(), err), nil
			}
			req.ProjectIp = ip
			hostCtx, cancel := s.hostOpContext(req.GetProject())
			stream, err := s.hostClient.StartProject(hostCtx, req)
			if err != nil {
				cancel()
				end(hostapi.SettledRevisionOf(err))
				return nil, err
			}
			d = &startDrain{ctx: hostCtx, project: req.GetProject(), ip: ip, proxy: s.proxy, recv: stream.Recv, cancel: cancel, end: end}
			return d.relayRecv(r.Context()), nil
		},
		func(ev *hostv1.StartEvent) bool { return ev.GetResult() != nil },
		func(f *hostv1.RelayFailure) *hostv1.StartEvent {
			return &hostv1.StartEvent{Event: &hostv1.StartEvent_Failure{Failure: f}}
		})
}

// errCLIGone ends the relay of a start to a CLI that has gone away.
var errCLIGone = errors.New("the CLI went away")

// startDrain is the operator's read of one host start: it notes the
// result and the stream's failure as events pass, and once the relay
// to the CLI is over reads on to the result. A start that succeeds has
// its browser listeners bound on ip before its result goes on, so the
// project answers in a browser as soon as the CLI reports it started.
type startDrain struct {
	// ctx is the host start's context, which carries the project for
	// the log.
	ctx     context.Context
	project string
	ip      string
	proxy   *operatorProxy
	recv    func() (*hostv1.StartEvent, error)
	cancel  context.CancelFunc
	end     func(settled *uint64)
	result  *hostv1.StartResult
	err     error
}

func (d *startDrain) take() (*hostv1.StartEvent, error) {
	ev, err := d.recv()
	if err != nil {
		d.err = err
		return nil, err
	}
	if res := ev.GetResult(); res != nil {
		d.result = res
		if res.GetState() == hostv1.StartState_START_STATE_SUCCEEDED {
			d.proxy.bindNow("start", d.project, d.ip)
		}
	}
	return ev, nil
}

// relayRecv is the relay's receive: the host's events while cli lasts,
// then errCLIGone in place of the next one.
func (d *startDrain) relayRecv(cli context.Context) func() (*hostv1.StartEvent, error) {
	return func() (*hostv1.StartEvent, error) {
		ev, err := d.take()
		if err != nil {
			return nil, err
		}
		if cli.Err() != nil {
			return nil, errCLIGone
		}
		return ev, nil
	}
}

// finish reads the host's stream on to the start's result when the
// relay ended before it, then ends the operation with the result's
// settle revision.
func (d *startDrain) finish(s *Server, route string) {
	defer d.cancel()
	for d.result == nil && d.err == nil {
		if _, err := d.take(); err != nil {
			select {
			case <-s.done:
				daemonlog.Infof(d.ctx, "%s: %s: the daemon is stopping; stopped reading the host's start (%v)", route, d.project, err)
			default:
				daemonlog.Errorf(d.ctx, "%s: %s: read the host's start after the CLI went away: %v", route, d.project, err)
			}
		}
	}
	if d.result == nil {
		// A refusal carries the host's settle revision; a read the
		// daemon's stop or a broken stream ended carries none.
		d.end(hostapi.SettledRevisionOf(d.err))
		return
	}
	settled := d.result.GetSettledRevision()
	d.end(&settled)
}

// startAllocationFailed is the event stream of a start of project whose
// address could not be allocated: its failed result alone. The stage
// and text are those the CLI showed when the host allocated during its
// "starting vm" step.
func startAllocationFailed(ctx context.Context, project string, err error) func() (*hostv1.StartEvent, error) {
	// A full pool is the user's to free: a refusal, not a daemon failure.
	daemonlog.Infof(ctx, "start: %s: refused: allocate project ip: %v", project, err)
	stage := "starting vm"
	msg := "start vm: allocate project ip: " + err.Error()
	ev := &hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{
		State: hostv1.StartState_START_STATE_FAILED,
		Error: &msg,
		Stage: &stage,
	}}}
	return func() (*hostv1.StartEvent, error) { return ev, nil }
}

// handleStartCancel serves POST /project/start/cancel?project=: 204
// once the host has cancelled the project's running start, 404 when
// none is running.
func (s *Server) handleStartCancel(w http.ResponseWriter, r *http.Request) {
	const route = "project/start/cancel"
	if r.Method != http.MethodPost {
		http.Error(w, route+": POST only", http.StatusMethodNotAllowed)
		return
	}
	project := r.URL.Query().Get("project")
	if project == "" {
		http.Error(w, route+": project query param required", http.StatusBadRequest)
		return
	}
	ctx := daemonlog.WithProject(r.Context(), project)
	if _, err := s.hostClient.CancelStart(ctx, &hostv1.CancelStartRequest{Project: project}); err != nil {
		writeHostError(ctx, w, route, project, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleProjectsBusy serves GET /project/busy: the projects whose start
// or stop is running.
func (s *Server) handleProjectsBusy(w http.ResponseWriter, r *http.Request) {
	const route = "project/busy"
	if r.Method != http.MethodGet {
		http.Error(w, route+": GET only", http.StatusMethodNotAllowed)
		return
	}
	req := &hostv1.ProjectsBusyRequest{}
	answerUnary(w, r.Context(), route, req, func(ctx context.Context, req *hostv1.ProjectsBusyRequest) (*hostv1.ProjectsBusyResponse, error) {
		return s.hostClient.ProjectsBusy(ctx, req)
	})
}
