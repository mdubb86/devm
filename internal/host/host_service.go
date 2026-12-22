package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/wire"
)

// hostService serves the host's gRPC API: it runs starts and stops in
// the daemon, one of each per project and never both at once, records
// how each start ended, reconciles projects, reports their state and
// volumes, keeps their secrets, purges the ones that are gone, keeps
// the recipes cache, answers whether a project can be attached to,
// opens and closes their egress passthrough windows, approves and
// records proposals of their config files, reports their VMs, sets
// the Mac's ssh-agent socket, captures, restores and keeps their
// snapshot archives, streams what it holds of each to a watcher, and
// takes in what a previous daemon left running.
type hostService struct {
	hostv1.UnimplementedHostServiceServer
	reg         *StartStopRegistry
	runner      *startRunner
	stopper     *stopRunner
	reconciler  *reconciler
	status      *statusReader
	secrets     secret.Backend
	volumes     *volumeLister
	purger      *purger
	recipes     *recipesCache
	configs     *projectConfigs
	attach      *attacher
	passthrough *passthroughWindows
	approvals   *approvals
	proposals   *proposals
	vms         vmReporter
	// agentSock holds the Mac's SSH_AUTH_SOCK for the agent bridge.
	agentSock *ProxyServer
	snapshots *snapshotCalls
	statusAll *statusAllReader
	// watch streams each change to the projects the host holds.
	watch *watchHub
	// pops are the guests' pop requests sent on watch, waiting on
	// PopResult.
	pops *popRequests
	// adopter takes in what a previous daemon left running, writing the
	// stores watch was made from.
	adopter *hostAdopter
}

// StartProject runs a start and streams its events. The start runs on
// its own context, never the stream's: only CancelStart cancels it. When
// the stream ends early the start goes on and its events are logged.
func (s *hostService) StartProject(req *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	project := req.GetProject()
	// A refusal carries the settle revision as the result does: the
	// start did no work, and the operator decides on the address.
	if err := projectname.ValidProjectName(project); err != nil {
		return s.watch.settledStatus(status.Error(codes.InvalidArgument, err.Error()))
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return s.watch.settledStatus(err)
	}
	if err := checkProjectIP(req.GetProjectIp()); err != nil {
		return s.watch.settledStatus(err)
	}
	ctx, cancel := context.WithCancel(daemonlog.WithProject(context.Background(), project))
	startedAt := time.Now().UTC()
	err := s.reg.beginStart(project, cancel, func() error {
		if err := WriteLastStart(s.runner.ident, project, wire.LastStart{State: "running", StartedAt: startedAt}); err != nil {
			return fmt.Errorf("record the start of %s: %w", project, err)
		}
		return nil
	})
	if err != nil {
		cancel()
		var running *StartRunningError
		var stopping *StopRunningError
		var purging *PurgeRunningError
		if errors.As(err, &running) || errors.As(err, &stopping) || errors.As(err, &purging) {
			return s.watch.settledStatus(status.Error(codes.FailedPrecondition, err.Error()))
		}
		daemonlog.Errorf(ctx, "start: %s: %v", project, err)
		return s.watch.settledStatus(status.Error(codes.Internal, err.Error()))
	}
	daemonlog.Infof(ctx, "start: %s: begun", project)

	q := newEventQueue[*hostv1.StartEvent]()
	// ended carries the result once the start has ended — recorded and
	// let go by the registry — so a caller that sees the result can
	// start again at once.
	ended := make(chan *hostv1.StartEvent, 1)
	go func() {
		defer cancel()
		var resultEvent *hostv1.StartEvent
		res := s.runner.run(ctx, req, func(ev *hostv1.StartEvent) {
			if ev.GetResult() != nil {
				resultEvent = ev
				return
			}
			if step := ev.GetStep(); step != nil {
				s.recordStep(ctx, project, startedAt, step.GetLabel())
			}
			q.push(ev)
		})
		if warning := s.recordResult(ctx, project, startedAt, res); warning != nil {
			q.push(warning)
		}
		s.reg.endStart(project)
		// Read once the run has returned: every state write it made has
		// published its record by then (watchHub).
		res.SettledRevision = s.watch.revision()
		ended <- resultEvent
	}()
	relayEvents(ctx, "start", project, func(ev *hostv1.StartEvent) error {
		validUTF8Event(ev)
		return stream.Send(ev)
	}, q, ended)
	return nil
}

// recordStep rewrites the running start's record with the step it is
// on, so status shows where it is and boot recovery where it died. A
// failure is logged; the start goes on, its record one step behind.
func (s *hostService) recordStep(ctx context.Context, project string, startedAt time.Time, label string) {
	ls := wire.LastStart{State: "running", Stage: &label, StartedAt: startedAt}
	if err := WriteLastStart(s.runner.ident, project, ls); err != nil {
		daemonlog.Errorf(ctx, "start: %s: record the step %q: %v", project, label, err)
	}
}

// recordResult writes the finished start's last-start record, trying a
// second time if the first write fails. When it cannot, the start has
// still ended: the failure is logged, and returned as a warning for the
// stream so the caller knows the record is wrong.
func (s *hostService) recordResult(ctx context.Context, project string, startedAt time.Time, res *hostv1.StartResult) *hostv1.StartEvent {
	err := s.writeResult(ctx, project, startedAt, res)
	if err == nil {
		return nil
	}
	path, pathErr := lastStartPath(s.runner.ident, project)
	if pathErr != nil {
		path = project + "'s last-start record"
	}
	daemonlog.Errorf(ctx, "start: %s: record the result: %v", project, err)
	text := fmt.Sprintf("devm could not record the result of this start in %s: %v", path, err)
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Warning{Warning: &hostv1.Warning{Text: text}}}
}

func (s *hostService) writeResult(ctx context.Context, project string, startedAt time.Time, res *hostv1.StartResult) error {
	finishedAt := time.Now().UTC()
	ls := wire.LastStart{Stage: res.Stage, Error: res.Error, StartedAt: startedAt, FinishedAt: &finishedAt}
	switch res.GetState() {
	case hostv1.StartState_START_STATE_SUCCEEDED:
		ls.State = "succeeded"
	case hostv1.StartState_START_STATE_FAILED:
		ls.State = "failed"
	case hostv1.StartState_START_STATE_CANCELLED:
		ls.State = "cancelled"
	default:
		return fmt.Errorf("the result has unknown state %s", res.GetState())
	}
	err := WriteLastStart(s.runner.ident, project, ls)
	if err == nil {
		return nil
	}
	daemonlog.Infof(ctx, "start: %s: record the result (%s): %v; trying again", project, ls.State, err)
	return WriteLastStart(s.runner.ident, project, ls)
}

// runEvent is an event of a start or a stop.
type runEvent interface {
	GetLine() *hostv1.OutputLine
}

// relayEvents sends a run's events (what: "start", "stop") with send as
// they come, and the result from ended last. After a failed send the
// stream is gone: the remaining output lines go to the log instead. The
// runner logs its steps, warnings and result itself. ctx is the run's,
// carrying the project for the log.
func relayEvents[E runEvent](ctx context.Context, what, project string, send func(E) error, q *eventQueue[E], ended <-chan E) {
	alive := true
	deliver := func(ev E) {
		if alive {
			err := send(ev)
			if err == nil {
				return
			}
			alive = false
			daemonlog.Infof(ctx, "%s: %s: the stream ended (%v); the %s goes on", what, project, err, what)
		}
		if line := ev.GetLine(); line != nil {
			daemonlog.Infof(ctx, "%s: %s: %s", what, project, line.GetText())
		}
	}
	for {
		select {
		case <-q.wake:
			for _, ev := range q.take() {
				deliver(ev)
			}
		case result := <-ended:
			// The run has ended: nothing more is queued.
			for _, ev := range q.take() {
				deliver(ev)
			}
			deliver(result)
			return
		}
	}
}

// validUTF8Event replaces the bytes of ev's text that are not valid
// UTF-8 with U+FFFD. Guest output can be any bytes, and an event with
// invalid UTF-8 in a string field cannot be marshalled: the stream
// would end there.
func validUTF8Event(ev *hostv1.StartEvent) {
	switch e := ev.GetEvent().(type) {
	case *hostv1.StartEvent_Line:
		e.Line.Text = validUTF8(e.Line.GetText())
	case *hostv1.StartEvent_Warning:
		e.Warning.Text = validUTF8(e.Warning.GetText())
	case *hostv1.StartEvent_Result:
		if e.Result.Stage != nil {
			stage := validUTF8(*e.Result.Stage)
			e.Result.Stage = &stage
		}
		if e.Result.Error != nil {
			msg := validUTF8(*e.Result.Error)
			e.Result.Error = &msg
		}
	}
}

// validUTF8 replaces the bytes of s that are not valid UTF-8 with
// U+FFFD.
func validUTF8(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// eventQueue hands events from a runner to its relay without blocking
// the runner on a slow stream.
type eventQueue[E any] struct {
	mu     sync.Mutex
	events []E
	wake   chan struct{}
}

func newEventQueue[E any]() *eventQueue[E] {
	return &eventQueue[E]{wake: make(chan struct{}, 1)}
}

func (q *eventQueue[E]) push(ev E) {
	q.mu.Lock()
	q.events = append(q.events, ev)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *eventQueue[E]) take() []E {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.events
	q.events = nil
	return out
}

// CancelStart cancels project's running start and returns at once; the
// start's stream carries the CANCELLED result once its cleanup is done.
func (s *hostService) CancelStart(ctx context.Context, req *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !s.reg.cancelStart(project) {
		return nil, status.Errorf(codes.NotFound, "no start is running for %s", project)
	}
	daemonlog.Infof(ctx, "start: %s: cancel requested", project)
	return &hostv1.CancelStartResponse{}, nil
}

// ProjectsBusy lists, sorted, the projects whose start and whose stop
// the daemon is running. It answers from the registry alone, so no
// project's on-disk state can fail it.
func (s *hostService) ProjectsBusy(context.Context, *hostv1.ProjectsBusyRequest) (*hostv1.ProjectsBusyResponse, error) {
	starting, stopping := s.reg.busy()
	return &hostv1.ProjectsBusyResponse{Starting: starting, Stopping: stopping}, nil
}

// callerGone is the status to answer when ctx ended while a call waited
// for project's lock, or nil; category starts its log line. A caller
// that gave up must not find the change made after the fact: it was
// told the call failed.
func callerGone(ctx context.Context, category, project string) error {
	if err := ctx.Err(); err != nil {
		daemonlog.Infof(ctx, "%s: %s: the caller went away while waiting for the project lock (%v); nothing changed", category, project, err)
		return status.FromContextError(err).Err()
	}
	return nil
}
