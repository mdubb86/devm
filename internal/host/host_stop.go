package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/wire"
)

// stopStep is one step of a stop or teardown. run must succeed when
// what it removes is already gone, so a run cut short can be run again.
type stopStep struct {
	label string
	run   func(ctx context.Context, name string) error
	// failLater lets the steps after a failed run go ahead; the failure
	// fails the whole run once they have.
	failLater bool
}

// stepWarnings is a step's error that does not fail it: the step did
// its job, and each text is worth telling the user.
type stepWarnings struct{ texts []string }

func (w *stepWarnings) Error() string { return strings.Join(w.texts, "; ") }

// stopVMLabel is the label of the step that stops the VM.
const stopVMLabel = "stopping the vm"

// vmTeardownSteps is how many of destroyProjectSteps undo a VM: stop it,
// terminate its sync sessions, delete it and remove its baseline. A
// failed start's rollback runs these; a teardown runs them all.
const vmTeardownSteps = 4

// destroyProjectSteps is the ordered tail of a teardown. The caller
// holds the project lock.
func (o *ProjectOps) destroyProjectSteps() []stopStep {
	return []stopStep{
		{label: stopVMLabel, run: func(ctx context.Context, name string) error {
			// The disk is deleted next, so the project's egress policy
			// state goes too. A stop that failed leaves the disk alone:
			// the VM may still be running.
			if err := o.stopVMLocked(ctx, name, true); err != nil {
				return fmt.Errorf("stop VM %s: %w", name, err)
			}
			return nil
		}},
		// A session that outlives its VM would be warm-attached by the
		// next start and keep redialing the deleted VM, so a failure
		// fails the teardown, once the VM is deleted.
		{label: "terminating sync sessions", failLater: true, run: func(ctx context.Context, name string) error {
			if err := o.terminateSessions(ctx, name); err != nil {
				return fmt.Errorf("terminate mutagen sessions: %w", err)
			}
			return nil
		}},
		{label: "deleting the vm", run: o.deleteVMLocked},
		// A baseline left behind would make the next VM of this name
		// count as provisioned before a start finished provisioning it.
		{label: "removing the baseline", run: func(_ context.Context, name string) error {
			if err := RemoveStateCfg(o.cfg, name); err != nil {
				return fmt.Errorf("remove the baseline of %s: %w", name, err)
			}
			return nil
		}},
		// A last start left behind would keep the project in the status
		// listing.
		{label: "removing the last start", run: func(_ context.Context, name string) error {
			if err := RemoveLastStart(o.cfg, name); err != nil {
				return fmt.Errorf("remove the last start of %s: %w", name, err)
			}
			return nil
		}},
		// The folder keeps its last approval, so it can be set up again,
		// under a new project.name once that is approved. A binding left
		// behind would refuse that.
		{label: "releasing the folder", run: func(_ context.Context, name string) error {
			if err := ReleaseProjectFolders(o.cfg, name); err != nil {
				return fmt.Errorf("release the folder bound to %s: %w", name, err)
			}
			return nil
		}},
		// Without this a new project of the same name inherits stale ssh
		// keys. A failure is logged, not returned: leftover keys are inert
		// without a matching authorized_keys in a fresh VM.
		{label: "removing ssh keys", run: func(ctx context.Context, name string) error {
			if err := sshkeys.Remove(o.cfg, name); err != nil {
				daemonlog.Errorf(ctx, "stop: %s: remove ssh keys: %v (continuing)", name, err)
			}
			return nil
		}},
		{label: "removing leftover files", run: func(_ context.Context, name string) error {
			return reapPerProjectArtifacts(o.cfg, name)
		}},
	}
}

// reapPerProjectArtifacts removes what devm keeps per project that
// outlives tart's own delete: the VM's directory (tart's registry and
// its disk can disagree), the iron-proxy config and the softnet control
// socket. A path that cannot be removed is a warning, not a failure: the
// VM is already gone. Volumes, secrets, workspace files and logs are
// never touched.
func reapPerProjectArtifacts(cfg identity.Config, name string) error {
	var warnings []string
	for _, path := range perProjectArtifactPaths(cfg, name) {
		if err := os.RemoveAll(path); err != nil {
			warnings = append(warnings, fmt.Sprintf("remove %s: %v", path, err))
		}
	}
	if len(warnings) == 0 {
		return nil
	}
	return &stepWarnings{texts: warnings}
}

// perProjectArtifactPaths lists the paths reapPerProjectArtifacts
// removes.
func perProjectArtifactPaths(cfg identity.Config, name string) []string {
	paths := []string{
		filepath.Join(cfg.RuntimeDir(), "iron-proxy", name+".yaml"),
		SoftnetControlSock(cfg, name),
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".tart", "vms", name))
	}
	return paths
}

// runSteps runs steps in order on name. Each step runs on its own
// context from stepCtx, never on ctx: ctx ending stops the run at the
// next step boundary, never inside a step. onStep is called as each
// step begins, and warn with each warning a step gives. It returns the
// labels of the steps that succeeded, in order, whether ctx ended the
// run, and what failed: the step that stopped the run, joined with every
// failLater failure before it.
func runSteps(ctx context.Context, name string, steps []stopStep, stepCtx func() (context.Context, context.CancelFunc), onStep, warn func(string)) (done []string, interrupted bool, err error) {
	var later []error
	for _, st := range steps {
		if ctx.Err() != nil {
			return done, true, errors.Join(later...)
		}
		onStep(st.label)
		sctx, cancel := stepCtx()
		stepErr := st.run(sctx, name)
		cancel()
		var warnings *stepWarnings
		if errors.As(stepErr, &warnings) {
			for _, text := range warnings.texts {
				warn(text)
			}
			stepErr = nil
		}
		switch {
		case stepErr == nil:
			done = append(done, st.label)
		case st.failLater:
			later = append(later, stepErr)
		default:
			return done, false, errors.Join(append(later, stepErr)...)
		}
	}
	return done, false, errors.Join(later...)
}

// lockProject takes the project lock and returns its unlock.
func (o *ProjectOps) lockProject(name string) func() {
	return o.locks.Lock(name)
}

// removeRoutes drops every route of the project.
func (o *ProjectOps) removeRoutes(ctx context.Context, name string) error {
	removeProjectRoutes(ctx, o.routes, o.proxy, name)
	return nil
}

// vmListState reports whether tart lists name, and whether it runs.
func (o *ProjectOps) vmListState(ctx context.Context, name string) (present, running bool, err error) {
	vms, err := o.tr.List(ctx)
	if err != nil {
		return false, false, err
	}
	for _, vm := range vms {
		if vm.Name == name {
			return true, vm.Running, nil
		}
	}
	return false, false, nil
}

// vmNames names the host's VMs.
func (o *ProjectOps) vmNames(ctx context.Context) ([]string, error) {
	vms, err := o.tr.List(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(vms))
	for _, vm := range vms {
		names = append(names, vm.Name)
	}
	return names, nil
}

// captureLifecycleSnapshot captures name's entry, declared in cfg, from
// source, queueing behind any capture or restore of it that runs.
func (o *ProjectOps) captureLifecycleSnapshot(ctx context.Context, name string, cfg schema.Config, entry string, source wire.SnapshotSource) error {
	meta, err := captureFn(ctx, captureConfig(o.cfg, o.tr, name, &cfg, entry, source, false))
	if err != nil {
		return err
	}
	daemonlog.Infof(ctx, "snapshot: create: project=%s entry=%s ts=%s size=%d", name, entry, meta.TS, meta.SizeBytes)
	return nil
}

// stopOps are the project operations a stop runs. *ProjectOps
// implements them; tests use a fake.
type stopOps interface {
	lockProject(name string) func()
	destroyProjectSteps() []stopStep
	stopVMLocked(ctx context.Context, name string, destroy bool) error
	removeRoutes(ctx context.Context, name string) error
	vmListState(ctx context.Context, name string) (present, running bool, err error)
	captureLifecycleSnapshot(ctx context.Context, name string, cfg schema.Config, entry string, source wire.SnapshotSource) error
}

var _ stopOps = (*ProjectOps)(nil)

// stopRunner runs `devm stop` and `devm teardown` for a project in the
// daemon.
type stopRunner struct {
	ops   stopOps
	ident identity.Config
}

// stopVerb is the command a stop runs as: teardown when it destroys the
// VM.
func stopVerb(destroy bool) string {
	if destroy {
		return "teardown"
	}
	return "stop"
}

// appliedConfigForStop is the config a stop takes its lifecycle
// snapshots from: the one last applied to the sandbox, never the
// working copy, which the guest can rewrite to drop its own backups. A
// project never started has none, and nothing to snapshot. A config
// that cannot be read refuses the stop: which snapshots it owes is
// unknown. The refusal names no command, since stop, teardown and
// reconcile's recreate all meet it, and all take --skip-snapshot.
func (s *stopRunner) appliedConfigForStop(ctx context.Context, name string) (cfg schema.Config, refusal *string) {
	applied, err := GuestFacingConfig(s.ident, name)
	if err != nil {
		daemonlog.Errorf(ctx, "stop: %s: read the applied config: %v", name, err)
		text := fmt.Sprintf("cannot read the config applied to %s, so cannot tell which snapshots to take: %v; pass --skip-snapshot to go on without them", name, err)
		return schema.Config{}, &text
	}
	if applied == nil {
		return schema.Config{}, nil
	}
	return *applied, nil
}

// lifecycleSnapshots lists, in declaration order, the snapshot entries
// of cfg a stop (on_stop) or a teardown (on_teardown) captures.
func lifecycleSnapshots(cfg schema.Config, destroy bool) []string {
	var entries []string
	for name, entry := range cfg.Snapshots.Iter() {
		optIn := entry.OnStop
		if destroy {
			optIn = entry.OnTeardown
		}
		// Unset is the schema default and does not opt in.
		if optIn != nil && *optIn {
			entries = append(entries, name)
		}
	}
	return entries
}

// lifecycleSource labels the captures of a stop or a teardown.
func lifecycleSource(destroy bool) wire.SnapshotSource {
	if destroy {
		return wire.SnapshotSourceOnTeardown
	}
	return wire.SnapshotSourceOnStop
}

// stoppedSnapshotRefusal is what a stop or teardown that would capture
// entry says when the VM is not running: a capture runs its hooks in
// the guest.
func stoppedSnapshotRefusal(entry string) string {
	return fmt.Sprintf("the sandbox is stopped, so the %s snapshot can't be taken; run `devm start` first, or pass --skip-snapshot", entry)
}

// teardownStartRefusal is what a teardown that would capture an
// on_teardown snapshot says while project's start runs: the snapshot
// needs a finished start.
func teardownStartRefusal(project string) string {
	return fmt.Sprintf("a start is running for %s; wait for it to finish so teardown can take its snapshot, or pass --skip-snapshot", project)
}

// teardownCancelledStartRefusal is what a teardown that would capture an
// on_teardown snapshot says once it has cancelled project's start: the
// start never finished, so there is no provisioned guest to snapshot.
func teardownCancelledStartRefusal(project string) string {
	return fmt.Sprintf("the start of %s was cancelled, so the on_teardown snapshot can't be taken; nothing was deleted. Run `devm start`, or pass --skip-snapshot", project)
}

// preview answers what a stop of req.Project would do, before the CLI
// asks the user to confirm it. startRunning is whether the project's
// start runs now.
func (s *stopRunner) preview(ctx context.Context, req *hostv1.StopPreviewRequest, startRunning bool) (*hostv1.StopPreviewResponse, error) {
	name := req.GetProject()
	resp := &hostv1.StopPreviewResponse{}
	var cfg schema.Config
	if !req.GetSkipSnapshot() {
		applied, refusal := s.appliedConfigForStop(ctx, name)
		if refusal != nil {
			resp.Refusal = refusal
			return resp, nil
		}
		cfg = applied
	}
	entries := lifecycleSnapshots(cfg, req.GetDestroy())
	if len(entries) == 0 {
		return resp, nil
	}
	present, running, err := s.ops.vmListState(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("check whether %s is running: %w", name, err)
	}
	// A stop cancels a running start and goes without its on_stop
	// snapshot, whatever state the start left the VM in; a teardown
	// would lose its on_teardown one, so it refuses.
	switch {
	case startRunning && req.GetDestroy():
		refusal := teardownStartRefusal(name)
		resp.Refusal = &refusal
	case startRunning:
	case present && !running:
		refusal := stoppedSnapshotRefusal(entries[0])
		resp.Refusal = &refusal
	}
	return resp, nil
}

// run runs one stop to the end. startEnded, when not nil, is the end of
// the start beginStop cancelled. Every event goes to emit, the result
// last, and the result is also returned. ctx is the stop's own context:
// when it ends, the stop ends at the next step boundary, INTERRUPTED.
func (s *stopRunner) run(ctx context.Context, req *hostv1.StopProjectRequest, startEnded <-chan struct{}, emit func(*hostv1.StopEvent)) *hostv1.StopResult {
	r := &stopRun{stopRunner: s, name: req.GetProject(), req: req, emit: emit}
	res := r.stop(ctx, startEnded)
	verb := stopVerb(req.GetDestroy())
	switch res.GetState() {
	case hostv1.StopState_STOP_STATE_SUCCEEDED:
		daemonlog.Infof(ctx, "stop: %s: %s succeeded", r.name, verb)
	case hostv1.StopState_STOP_STATE_FAILED:
		daemonlog.Errorf(ctx, "stop: %s: %s failed after %q: %s", r.name, verb, res.GetStepsDone(), res.GetError())
	default:
		daemonlog.Infof(ctx, "stop: %s: %s %s after %q: %s", r.name, verb, res.GetState(), res.GetStepsDone(), res.GetError())
	}
	emit(&hostv1.StopEvent{Event: &hostv1.StopEvent_Result{Result: res}})
	return res
}

// stopRun is one stop's state.
type stopRun struct {
	*stopRunner
	name string
	req  *hostv1.StopProjectRequest
	emit func(*hostv1.StopEvent)
}

func (r *stopRun) step(ctx context.Context, label string) {
	daemonlog.Infof(ctx, "stop: %s: %s", r.name, label)
	r.emit(&hostv1.StopEvent{Event: &hostv1.StopEvent_Step{Step: &hostv1.Step{Label: label}}})
}

func (r *stopRun) line(text string) {
	r.emit(&hostv1.StopEvent{Event: &hostv1.StopEvent_Line{Line: &hostv1.OutputLine{Text: text}}})
}

// warning tells the user of a failure the step went on past, and logs
// it as the failure it is.
func (r *stopRun) warning(ctx context.Context, text string) {
	daemonlog.Errorf(ctx, "stop: %s: %s (continuing)", r.name, text)
	r.emit(&hostv1.StopEvent{Event: &hostv1.StopEvent_Warning{Warning: &hostv1.Warning{Text: text}}})
}

// stopResult is a result in state after the steps done, with err as its
// error when not nil.
func stopResult(state hostv1.StopState, done []string, err error) *hostv1.StopResult {
	res := &hostv1.StopResult{State: state, StepsDone: done}
	if err != nil {
		msg := err.Error()
		res.Error = &msg
	}
	return res
}

func refusedStop(text string) *hostv1.StopResult {
	return &hostv1.StopResult{State: hostv1.StopState_STOP_STATE_REFUSED, Error: &text}
}

// stop cancels a running start and waits for it to end, refuses what
// it must, then runs the stop's steps under the project lock: the
// lifecycle snapshots while the guest is still up, the routes, and the
// stop or the teardown tail.
func (r *stopRun) stop(ctx context.Context, startEnded <-chan struct{}) *hostv1.StopResult {
	destroy := r.req.GetDestroy()
	// Nothing below is cut short by ctx: only the step boundaries look
	// at it.
	work := context.WithoutCancel(ctx)

	cancelledStart := false
	if startEnded != nil {
		r.line(fmt.Sprintf("cancelling the start of %s; waiting for it to clean up", r.name))
		select {
		case <-startEnded:
		case <-ctx.Done():
			return stopResult(hostv1.StopState_STOP_STATE_INTERRUPTED, nil, nil)
		}
		cancelledStart = true
	}

	var cfg schema.Config
	if !r.req.GetSkipSnapshot() {
		applied, refusal := r.appliedConfigForStop(ctx, r.name)
		if refusal != nil {
			return refusedStop(*refusal)
		}
		cfg = applied
	}
	entries := lifecycleSnapshots(cfg, destroy)
	// The start never finished, and its rollback stopped or removed the
	// VM: there is no provisioned guest to snapshot. A stop goes ahead
	// without it; a teardown never deletes a disk without its
	// on_teardown snapshot.
	if cancelledStart && len(entries) > 0 {
		if destroy {
			return refusedStop(teardownCancelledStartRefusal(r.name))
		}
		r.line(fmt.Sprintf("the start of %s was cancelled, so no on_stop snapshot was taken", r.name))
	}

	unlock := r.ops.lockProject(r.name)
	defer unlock()

	var steps []stopStep
	if !cancelledStart && len(entries) > 0 {
		// A capture runs its hooks in the guest, so a VM that exists but
		// is not running is refused; one that no longer exists has
		// nothing to snapshot.
		present, running, err := r.ops.vmListState(work, r.name)
		if err != nil {
			return stopResult(hostv1.StopState_STOP_STATE_FAILED, nil, fmt.Errorf("check whether %s is running: %w", r.name, err))
		}
		switch {
		case !present:
			r.line(fmt.Sprintf("VM %s does not exist, so no lifecycle snapshot is taken.", r.name))
		case !running:
			return refusedStop(stoppedSnapshotRefusal(entries[0]))
		default:
			steps = append(steps, r.snapshotStep(cfg, entries, lifecycleSource(destroy)))
		}
	}
	if r.req.GetDropRoutes() {
		steps = append(steps, stopStep{label: "removing routes", run: r.ops.removeRoutes})
	}
	if destroy {
		steps = append(steps, r.ops.destroyProjectSteps()...)
	} else {
		steps = append(steps, stopStep{label: stopVMLabel, run: func(ctx context.Context, name string) error {
			if err := r.ops.stopVMLocked(ctx, name, false); err != nil {
				return fmt.Errorf("stop VM %s: %w", name, err)
			}
			return nil
		}})
	}

	stepCtx := func() (context.Context, context.CancelFunc) { return context.WithCancel(work) }
	step := func(label string) { r.step(ctx, label) }
	warning := func(text string) { r.warning(ctx, text) }
	done, interrupted, err := runSteps(ctx, r.name, steps, stepCtx, step, warning)
	switch {
	case interrupted:
		return stopResult(hostv1.StopState_STOP_STATE_INTERRUPTED, done, err)
	case err != nil:
		return stopResult(hostv1.StopState_STOP_STATE_FAILED, done, err)
	}

	if !destroy {
		if cancelledStart {
			// A start whose VM had no provisioned disk deletes it when it
			// is cancelled.
			present, _, err := r.ops.vmListState(work, r.name)
			if err != nil {
				return stopResult(hostv1.StopState_STOP_STATE_FAILED, done, fmt.Errorf("check whether the cancelled start of %s left a VM: %w", r.name, err))
			}
			if !present {
				r.line(fmt.Sprintf("The cancelled start of %s left no VM.", r.name))
				return stopResult(hostv1.StopState_STOP_STATE_SUCCEEDED, done, nil)
			}
		}
		r.line(fmt.Sprintf("Stopped VM %s. Disk preserved.", r.name))
	}
	return stopResult(hostv1.StopState_STOP_STATE_SUCCEEDED, done, nil)
}

// snapshotStep captures each of entries in order. A failure does not
// stop the others, so one failing entry does not hide a second; any
// failure fails the step, and the stop with it, before anything is
// stopped: destroying guest state after a failed capture would strand
// unsaved writes.
func (r *stopRun) snapshotStep(cfg schema.Config, entries []string, source wire.SnapshotSource) stopStep {
	return stopStep{label: "taking lifecycle snapshots", run: func(ctx context.Context, name string) error {
		var failures []string
		for _, entry := range entries {
			if err := r.ops.captureLifecycleSnapshot(ctx, name, cfg, entry, source); err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", entry, err))
			}
		}
		if len(failures) == 0 {
			return nil
		}
		return fmt.Errorf("lifecycle snapshots failed: %s", strings.Join(failures, "; "))
	}}
}

// StopPreview answers what a stop or teardown of the project would do,
// for the CLI's confirm prompt: whether its VM exists, the snapshots it
// would take, and the refusal it would meet.
func (s *hostService) StopPreview(ctx context.Context, req *hostv1.StopPreviewRequest) (*hostv1.StopPreviewResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidSessionProject(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	resp, err := s.stopper.preview(ctx, req, s.reg.startActive(project))
	if err != nil {
		daemonlog.Errorf(ctx, "stop: %s: preview: %v", project, err)
		return nil, status.Error(codes.Internal, err.Error())
	}
	return resp, nil
}

// StopProject runs a stop or teardown and streams its events. It runs on
// its own context, never the stream's: only CancelStop interrupts it.
// When the stream ends early the stop goes on and its events are
// logged. A refusal is the result, not an error, so the CLI shows it as
// it shows any result.
func (s *hostService) StopProject(req *hostv1.StopProjectRequest, stream hostv1.HostService_StopProjectServer) error {
	project := req.GetProject()
	// The name reaches mutagen session selectors (session termination),
	// where a ',' or '=' would widen what they match.
	if err := projectname.ValidSessionProject(project); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	ctx, cancel := context.WithCancel(daemonlog.WithProject(context.Background(), project))
	startEnded, err := s.reg.beginStop(project, cancel)
	if err != nil {
		cancel()
		var stopping *StopRunningError
		if errors.As(err, &stopping) {
			daemonlog.Infof(ctx, "stop: %s: refused: %v", project, err)
			return stream.Send(&hostv1.StopEvent{Event: &hostv1.StopEvent_Result{Result: refusedStop(err.Error())}})
		}
		daemonlog.Errorf(ctx, "stop: %s: %v", project, err)
		return status.Error(codes.Internal, err.Error())
	}
	daemonlog.Infof(ctx, "stop: %s: %s begun", project, stopVerb(req.GetDestroy()))

	q := newEventQueue[*hostv1.StopEvent]()
	// ended carries the result once the stop has ended and the registry
	// has let it go, so a caller that sees the result can start at once.
	ended := make(chan *hostv1.StopEvent, 1)
	go func() {
		defer cancel()
		var resultEvent *hostv1.StopEvent
		s.stopper.run(ctx, req, startEnded, func(ev *hostv1.StopEvent) {
			if ev.GetResult() != nil {
				resultEvent = ev
				return
			}
			q.push(ev)
		})
		s.reg.endStop(project)
		ended <- resultEvent
	}()
	relayEvents(ctx, "stop", project, func(ev *hostv1.StopEvent) error {
		validUTF8StopEvent(ev)
		return stream.Send(ev)
	}, q, ended)
	return nil
}

// validUTF8StopEvent is validUTF8Event for a stop's event: a snapshot
// hook's failure can carry guest output.
func validUTF8StopEvent(ev *hostv1.StopEvent) {
	switch e := ev.GetEvent().(type) {
	case *hostv1.StopEvent_Line:
		e.Line.Text = validUTF8(e.Line.GetText())
	case *hostv1.StopEvent_Warning:
		e.Warning.Text = validUTF8(e.Warning.GetText())
	case *hostv1.StopEvent_Result:
		if e.Result.Error != nil {
			msg := validUTF8(*e.Result.Error)
			e.Result.Error = &msg
		}
	}
}

// CancelStop asks project's running stop to end at its next step
// boundary and returns at once; the stop's stream carries the
// INTERRUPTED result, with the steps that ran.
func (s *hostService) CancelStop(ctx context.Context, req *hostv1.CancelStopRequest) (*hostv1.CancelStopResponse, error) {
	project := req.GetProject()
	if !s.reg.cancelStop(project) {
		return nil, status.Errorf(codes.NotFound, "no stop is running for %s", project)
	}
	daemonlog.Infof(ctx, "stop: %s: cancel requested", project)
	return &hostv1.CancelStopResponse{}, nil
}
