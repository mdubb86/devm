package host

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

const stopTestProject = "proj"

// destroyLabels are the labels of the real teardown tail, in order.
func destroyLabels() []string {
	var labels []string
	for _, st := range (&ProjectOps{}).destroyProjectSteps() {
		labels = append(labels, st.label)
	}
	return labels
}

type stopFixture struct {
	ops    *StopOpsForTest
	reg    *StartStopRegistry
	client hostv1.HostServiceClient
}

func newStopFixture(t *testing.T) *stopFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ops := &StopOpsForTest{Present: true, Running: true}
	reg := &StartStopRegistry{}
	svc := &hostService{reg: reg, stopper: &stopRunner{ops: ops, ident: identity.Prod}}
	client, closeFn, err := Dial(svc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })
	return &stopFixture{ops: ops, reg: reg, client: client}
}

// applied records cfg as the config last applied to the project.
func (f *stopFixture) applied(t *testing.T, cfg schema.Config) {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(identity.Prod, stopTestProject, StateSnapshot{Cfg: cfg}))
}

// stop runs req and returns its events before the result, and the
// result, which must be the last event.
func (f *stopFixture) stop(t *testing.T, req *hostv1.StopProjectRequest) ([]*hostv1.StopEvent, *hostv1.StopResult) {
	t.Helper()
	stream, err := f.client.StopProject(t.Context(), req)
	require.NoError(t, err)
	var events []*hostv1.StopEvent
	for {
		ev, err := stream.Recv()
		require.NoError(t, err)
		if res := ev.GetResult(); res != nil {
			_, err := stream.Recv()
			require.ErrorIs(t, err, io.EOF, "the result is the last event")
			return events, res
		}
		events = append(events, ev)
	}
}

func stepLabels(events []*hostv1.StopEvent) []string {
	var out []string
	for _, ev := range events {
		if s := ev.GetStep(); s != nil {
			out = append(out, s.GetLabel())
		}
	}
	return out
}

func lineTexts(events []*hostv1.StopEvent) []string {
	var out []string
	for _, ev := range events {
		if l := ev.GetLine(); l != nil {
			out = append(out, l.GetText())
		}
	}
	return out
}

// snapshotsCfg declares entries, each opted in for on_stop and/or
// on_teardown as given.
func snapshotsCfg(entries ...snapEntry) schema.Config {
	cfg := schema.Config{Project: schema.Project{Name: stopTestProject}}
	for _, e := range entries {
		cfg.Snapshots.Set(e.name, schema.Snapshot{OnStop: boolPtr(e.onStop), OnTeardown: boolPtr(e.onTeardown)})
	}
	return cfg
}

// snapEntry is a snapshot entry and what it is opted in for.
type snapEntry struct {
	name               string
	onStop, onTeardown bool
}

// beginFakeStart registers a running start of the project that, once
// cancelled, records its rollback and ends when release is closed.
func beginFakeStart(t *testing.T, f *stopFixture, release <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, f.reg.beginStart(stopTestProject, cancel, func() error { return nil }))
	go func() {
		<-ctx.Done()
		<-release
		f.ops.record("start rolled back")
		f.reg.endStart(stopTestProject)
	}()
}

func TestStopProject_Preserve(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onStop: true}, snapEntry{name: "td", onTeardown: true}))

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Nil(t, res.Error)
	assert.Equal(t, []string{"lock", "snapshot:pg:on_stop", "stopVM(destroy=false)", "unlock"}, f.ops.Calls())
	assert.Equal(t, []string{"taking lifecycle snapshots", stopVMLabel}, res.GetStepsDone())
	assert.Equal(t, res.GetStepsDone(), stepLabels(events))
	assert.Equal(t, []string{"Stopped VM proj. Disk preserved."}, lineTexts(events))
	assert.False(t, f.reg.cancelStop(stopTestProject), "the stop is no longer registered")
}

func TestStopProject_DestroyRunsTailInOrder(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onStop: true}, snapEntry{name: "td", onTeardown: true}))

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, DropRoutes: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	want := []string{"lock", "snapshot:td:on_teardown", "removeRoutes"}
	for _, label := range destroyLabels() {
		want = append(want, "step:"+label)
	}
	want = append(want, "unlock")
	assert.Equal(t, want, f.ops.Calls())
	wantDone := append([]string{"taking lifecycle snapshots", "removing routes"}, destroyLabels()...)
	assert.Equal(t, wantDone, res.GetStepsDone())
	assert.Equal(t, wantDone, stepLabels(events))
}

// A recreate (a teardown without DropRoutes) keeps the project's
// reserved routes; its user routes go with the IP the stop releases.
func TestStopProject_DestroyWithoutDropRoutesKeepsReservedRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const ip = "127.42.0.9"
	routes := route.New(identity.Prod.TLD)
	ops := realDestroyOps(t, routes)
	ironProxyState.put(stopTestProject, projectInfo{ProjectIP: ip})
	t.Cleanup(func() { ironProxyState.del(stopTestProject) })
	reserved := route.ReservedHealth(stopTestProject, ip, identity.Prod.TLD)
	require.NoError(t, routes.ApplyReserved(stopTestProject, reserved))
	require.NoError(t, routes.Apply(stopTestProject, []route.Route{
		{Hostname: "web.test", BackendHost: ip, BackendPort: 3000, Project: stopTestProject},
	}))
	client, closeFn, err := Dial(&hostService{reg: &StartStopRegistry{}, stopper: &stopRunner{ops: ops, ident: identity.Prod}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })
	f := &stopFixture{client: client}

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, destroyLabels(), res.GetStepsDone(), "no route-removal step runs")
	assert.Empty(t, projectUserRoutes(routes, stopTestProject, identity.Prod.TLD), "the user routes go with the IP")
	assert.Equal(t, []route.Route{reserved}, routes.AllByProject()[stopTestProject], "the reserved routes stay")
}

// The real teardown tail, and the prefix of it a failed start's rollback
// runs.
func TestDestroyProjectSteps_Order(t *testing.T) {
	assert.Equal(t, []string{
		stopVMLabel, "terminating sync sessions", "deleting the vm", "removing the baseline",
		"removing the last start", "releasing the folder", "removing ssh keys", "removing leftover files",
	}, destroyLabels())
	assert.Equal(t, []string{stopVMLabel, "terminating sync sessions", "deleting the vm", "removing the baseline"}, destroyLabels()[:vmTeardownSteps])
}

func TestStopProject_CancelsRunningStartFirst(t *testing.T) {
	f := newStopFixture(t)
	release := make(chan struct{})
	beginFakeStart(t, f, release)
	f.ops.OnStep = func(string) {
		// No start can begin while the stop runs.
		err := f.reg.beginStart(stopTestProject, func() {}, func() error { return nil })
		var stopping *StopRunningError
		assert.ErrorAs(t, err, &stopping)
	}
	close(release)

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, []string{"start rolled back", "lock", "stopVM(destroy=false)", "unlock"}, f.ops.Calls())
	assert.Contains(t, lineTexts(events), "cancelling the start of proj; waiting for it to clean up")
	assert.False(t, f.reg.startActive(stopTestProject))
}

// A stop with no start running goes straight to the stop.
func TestStopProject_NoStartRunningStopsAtOnce(t *testing.T) {
	f := newStopFixture(t)

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.NotContains(t, lineTexts(events), "cancelling the start of proj; waiting for it to clean up")
}

// A cancel while the stop waits for the start it cancelled stops
// waiting: nothing is stopped, and the start's cleanup goes on.
func TestStopProject_CancelWhileWaitingForTheStart(t *testing.T) {
	f := newStopFixture(t)
	release := make(chan struct{})
	beginFakeStart(t, f, release)

	stream, err := f.client.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})
	require.NoError(t, err)
	ev, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, "cancelling the start of proj; waiting for it to clean up", ev.GetLine().GetText())
	_, err = f.client.CancelStop(t.Context(), &hostv1.CancelStopRequest{Project: stopTestProject})
	require.NoError(t, err)
	ev, err = stream.Recv()
	require.NoError(t, err)

	res := ev.GetResult()
	require.NotNil(t, res)
	assert.Equal(t, hostv1.StopState_STOP_STATE_INTERRUPTED, res.GetState())
	assert.Empty(t, res.GetStepsDone())
	assert.Empty(t, f.ops.Calls())
	close(release)
}

// A stop that cancelled a start skips the on_stop snapshot, since the
// start never finished, says so, and succeeds.
func TestStopProject_AfterACancelledStartTakesNoSnapshot(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onStop: true}))
	release := make(chan struct{})
	beginFakeStart(t, f, release)
	close(release)

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Contains(t, lineTexts(events), "the start of proj was cancelled, so no on_stop snapshot was taken")
	assert.NotContains(t, f.ops.Calls(), "snapshot:pg:on_stop")
	assert.Contains(t, f.ops.Calls(), "stopVM(destroy=false)")
}

// A first start torn down by its cancel leaves no disk: the stop does
// not claim one was preserved.
func TestStopProject_AfterACancelledFirstStartSaysNoVMIsLeft(t *testing.T) {
	f := newStopFixture(t)
	gone := false
	f.ops.PresentAfterStop = &gone
	release := make(chan struct{})
	beginFakeStart(t, f, release)
	close(release)

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Contains(t, lineTexts(events), "The cancelled start of proj left no VM.")
	assert.NotContains(t, lineTexts(events), "Stopped VM proj. Disk preserved.")
}

// A teardown that cancelled a start never deletes the disk without its
// on_teardown snapshot: it refuses, and no step runs.
func TestStopProject_TeardownRefusesCancelledStartWithTeardownSnapshot(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onTeardown: true}))
	release := make(chan struct{})
	beginFakeStart(t, f, release)
	close(release)

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, DropRoutes: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_REFUSED, res.GetState())
	require.NotNil(t, res.Error)
	assert.Equal(t, "the start of proj was cancelled, so the on_teardown snapshot can't be taken; nothing was deleted. Run `devm start`, or pass --skip-snapshot", *res.Error)
	assert.Empty(t, res.GetStepsDone())
	assert.Equal(t, []string{"start rolled back"}, f.ops.Calls())
}

// --skip-snapshot still tears down after cancelling a start.
func TestStopProject_TeardownWithSkipSnapshotAfterACancelledStartTearsDown(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onTeardown: true}))
	release := make(chan struct{})
	beginFakeStart(t, f, release)
	close(release)

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, destroyLabels(), res.GetStepsDone())
}

// A failed lifecycle snapshot fails the stop before anything is stopped,
// and one failing entry does not keep the next from being tried: the
// error names every failure.
func TestStopProject_SnapshotFailureAborts(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "a", onStop: true}, snapEntry{name: "b", onStop: true}, snapEntry{name: "c", onStop: true}))
	f.ops.SnapErr = map[string]error{"a": errors.New("hook a broke"), "c": errors.New("hook c broke")}

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Error)
	assert.Equal(t, "lifecycle snapshots failed: a: hook a broke; c: hook c broke", *res.Error)
	assert.Equal(t, []string{"lock", "snapshot:a:on_stop", "snapshot:b:on_stop", "snapshot:c:on_stop", "unlock"}, f.ops.Calls())
	assert.Empty(t, res.GetStepsDone())
}

// --skip-snapshot takes no snapshot, and does not read the applied
// config at all.
func TestStopProject_SkipSnapshotBypassesAll(t *testing.T) {
	f := newStopFixture(t)
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(StateDir(identity.Prod), stopTestProject+".json"), []byte("not json"), 0o600))

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, []string{"lock", "stopVM(destroy=false)", "unlock"}, f.ops.Calls())
}

// An applied config that cannot be read fails the stop, and says how to
// go on without its snapshots.
func TestStopProject_UnreadableAppliedConfigRefuses(t *testing.T) {
	f := newStopFixture(t)
	writeUnreadableBaseline(t)

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_REFUSED, res.GetState())
	assert.Equal(t, unreadableBaselineRefusal(), res.GetError())
	assert.Empty(t, f.ops.Calls())
}

// The preview refuses as the stop would, before the CLI asks anything.
func TestStopPreview_UnreadableAppliedConfigRefuses(t *testing.T) {
	f := newStopFixture(t)
	writeUnreadableBaseline(t)

	resp, err := f.client.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: stopTestProject, Destroy: true})

	require.NoError(t, err)
	assert.Equal(t, unreadableBaselineRefusal(), resp.GetRefusal())
	assert.Empty(t, f.ops.Calls())
}

// unreadableBaselineRefusal is what a stop says of writeUnreadableBaseline's
// baseline. It names no command: stop, teardown and reconcile's
// recreate all meet it.
func unreadableBaselineRefusal() string {
	path := filepath.Join(StateDir(identity.Prod), stopTestProject+".json")
	return "cannot read the config applied to proj, so cannot tell which snapshots to take: baseline " + path +
		" does not parse: invalid character 'o' in literal null (expecting 'u'); pass --skip-snapshot to go on without them"
}

// writeUnreadableBaseline writes the project's baseline as text that is
// not JSON.
func writeUnreadableBaseline(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(StateDir(identity.Prod), stopTestProject+".json"), []byte("not json"), 0o600))
}

// A lifecycle snapshot needs a running guest: a VM that exists but is
// stopped is refused before anything is stopped or deleted.
func TestStopProject_StoppedVMWithLifecycleSnapshotRefuses(t *testing.T) {
	f := newStopFixture(t)
	f.ops.Running = false
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onStop: true, onTeardown: true}))

	for _, destroy := range []bool{false, true} {
		_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: destroy})

		require.Equal(t, hostv1.StopState_STOP_STATE_REFUSED, res.GetState())
		assert.Equal(t, "the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot", res.GetError())
	}
	assert.Equal(t, []string{"lock", "unlock", "lock", "unlock"}, f.ops.Calls())
}

// A teardown of a VM that no longer exists has nothing to snapshot: it
// takes none and finishes the cleanup. This is the retry of a teardown
// that deleted the VM but stopped before the end.
func TestStopProject_AbsentVMFinishesTheCleanup(t *testing.T) {
	f := newStopFixture(t)
	f.ops.Present, f.ops.Running = false, false
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onTeardown: true}))

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Contains(t, lineTexts(events), "VM proj does not exist, so no lifecycle snapshot is taken.")
	assert.Equal(t, destroyLabels(), res.GetStepsDone())
}

// A route the host could not drop fails the teardown before the VM is
// stopped or anything deleted.
func TestStopProject_RouteRemovalFailureFailsBeforeTheStop(t *testing.T) {
	f := newStopFixture(t)
	f.ops.RoutesErr = errors.New("routes broke")

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, DropRoutes: true, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_FAILED, res.GetState())
	assert.Equal(t, "routes broke", res.GetError())
	assert.Empty(t, res.GetStepsDone())
	assert.Equal(t, []string{"lock", "removeRoutes", "unlock"}, f.ops.Calls())
}

// A failed step stops the teardown there, and what ran is reported.
func TestStopProject_StepFailureStopsTheTeardown(t *testing.T) {
	f := newStopFixture(t)
	f.ops.StepErr = map[string]error{"removing the baseline": errors.New("disk full")}

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_FAILED, res.GetState())
	assert.Equal(t, "disk full", res.GetError())
	assert.Equal(t, destroyLabels()[:3], res.GetStepsDone())
	assert.NotContains(t, f.ops.Calls(), "step:removing the last start")
}

// Sessions the teardown could not terminate fail it, but only after
// every other step has run.
func TestStopProject_SessionTerminationFailureFailsAfterCleanup(t *testing.T) {
	f := newStopFixture(t)
	f.ops.StepErr = map[string]error{"terminating sync sessions": errors.New("session devm-proj-ws left")}

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_FAILED, res.GetState())
	assert.Equal(t, "session devm-proj-ws left", res.GetError())
	var want []string
	for _, label := range destroyLabels() {
		if label != "terminating sync sessions" {
			want = append(want, label)
		}
	}
	assert.Equal(t, want, res.GetStepsDone())
}

// A plain stop never terminates sessions or deletes anything.
func TestStopProject_PreserveRunsNoTeardownStep(t *testing.T) {
	f := newStopFixture(t)

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	for _, call := range f.ops.Calls() {
		assert.NotContains(t, call, "step:")
	}
}

// Cancelling a teardown during its second step stops it before the
// third and reports the two that ran; running the teardown again
// finishes it.
func TestStopProject_CancelBetweenSteps_RerunFinishes(t *testing.T) {
	f := newStopFixture(t)
	labels := destroyLabels()
	f.ops.OnStep = func(label string) {
		if label == labels[1] {
			_, err := f.client.CancelStop(context.Background(), &hostv1.CancelStopRequest{Project: stopTestProject})
			assert.NoError(t, err)
		}
	}

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, DropRoutes: true, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_INTERRUPTED, res.GetState(), res.GetError())
	assert.Equal(t, []string{"removing routes", labels[0], labels[1]}, res.GetStepsDone())
	assert.Nil(t, res.Error)
	assert.NotContains(t, f.ops.Calls(), "step:"+labels[2])
	assert.Equal(t, "unlock", f.ops.Calls()[len(f.ops.Calls())-1], "the lock is let go")

	f.ops.OnStep = nil
	_, res = f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, DropRoutes: true, SkipSnapshot: true})

	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, append([]string{"removing routes"}, labels...), res.GetStepsDone())
}

func TestCancelStop_NoStopRunningIsNotFound(t *testing.T) {
	f := newStopFixture(t)

	_, err := f.client.CancelStop(t.Context(), &hostv1.CancelStopRequest{Project: stopTestProject})

	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, "no stop is running for proj", status.Convert(err).Message())
}

// A second stop of a project whose stop runs is refused, as a result.
func TestStopProject_RefusedWhileAStopRuns(t *testing.T) {
	f := newStopFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	f.ops.OnStep = func(string) {
		close(entered)
		<-release
	}
	first, err := f.client.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: stopTestProject})
	require.NoError(t, err)
	<-entered

	f.ops.OnStep = nil
	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject})

	assert.Equal(t, hostv1.StopState_STOP_STATE_REFUSED, res.GetState())
	assert.Equal(t, "a stop is running for proj; wait for it to finish, then retry", res.GetError())
	close(release)
	for {
		ev, err := first.Recv()
		require.NoError(t, err)
		if ev.GetResult() != nil {
			assert.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, ev.GetResult().GetState())
			break
		}
	}
}

// invalidProjectText is the host's rejection of the project name "p,x".
const invalidProjectText = `invalid project name "p,x": "p,x" must be letters, digits, '-', '_' or '.', starting and ending with a letter or digit`

func TestStopProject_InvalidProjectIsInvalidArgument(t *testing.T) {
	f := newStopFixture(t)

	stream, err := f.client.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: "p,x"})
	require.NoError(t, err)
	_, err = stream.Recv()

	requireStatus(t, err, codes.InvalidArgument, invalidProjectText)
	assert.Empty(t, f.ops.Calls())
}

func TestStopPreview_InvalidProjectIsInvalidArgument(t *testing.T) {
	f := newStopFixture(t)

	_, err := f.client.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: "p,x"})

	requireStatus(t, err, codes.InvalidArgument, invalidProjectText)
	assert.Empty(t, f.ops.Calls())
}

func TestStopPreview_RefusalAndAbsentVM(t *testing.T) {
	cases := []struct {
		name         string
		cfg          schema.Config
		present      bool
		running      bool
		startRunning bool
		destroy      bool
		skipSnapshot bool
		wantRefusal  *string
	}{
		{
			name: "absent vm", cfg: snapshotsCfg(snapEntry{name: "pg", onTeardown: true}),
			destroy: true,
		},
		{
			name: "stopped vm with a snapshot", cfg: snapshotsCfg(snapEntry{name: "pg", onStop: true}),
			present:     true,
			wantRefusal: strPtr("the sandbox is stopped, so the pg snapshot can't be taken; run `devm start` first, or pass --skip-snapshot"),
		},
		{
			name: "stopped vm without a snapshot", cfg: snapshotsCfg(snapEntry{name: "pg", onTeardown: true}),
			present: true,
		},
		{
			name: "teardown while a start runs", cfg: snapshotsCfg(snapEntry{name: "pg", onTeardown: true}),
			present: true, running: true, startRunning: true, destroy: true,
			wantRefusal: strPtr("a start is running for proj; wait for it to finish so teardown can take its snapshot, or pass --skip-snapshot"),
		},
		{
			name: "stop while a start runs", cfg: snapshotsCfg(snapEntry{name: "pg", onStop: true}),
			present: true, running: true, startRunning: true,
		},
		{
			// The start is cancelled and the stop goes on without its
			// on_stop snapshot, as StopProject does.
			name: "stop while a start runs on a stopped vm", cfg: snapshotsCfg(snapEntry{name: "pg", onStop: true}),
			present: true, startRunning: true,
		},
		{
			name: "skip snapshot", cfg: snapshotsCfg(snapEntry{name: "pg", onTeardown: true}),
			present: true, startRunning: true, destroy: true, skipSnapshot: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newStopFixture(t)
			f.applied(t, tc.cfg)
			f.ops.Present, f.ops.Running = tc.present, tc.running
			if tc.startRunning {
				require.NoError(t, f.reg.beginStart(stopTestProject, func() {}, func() error { return nil }))
			}

			resp, err := f.client.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: stopTestProject, Destroy: tc.destroy, SkipSnapshot: tc.skipSnapshot})

			require.NoError(t, err)
			assert.Equal(t, tc.wantRefusal, resp.Refusal)
			assert.Empty(t, f.ops.Calls(), "a preview changes nothing")
		})
	}
}

func TestStopPreview_ListFailureIsAnError(t *testing.T) {
	f := newStopFixture(t)
	f.applied(t, snapshotsCfg(snapEntry{name: "pg", onStop: true}))
	f.ops.ListErr = errors.New("tart list broke")

	_, err := f.client.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: stopTestProject})

	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), "tart list broke")
}

// Each stop or teardown takes the snapshots opted in for it, in
// declaration order, and no other.
func TestLifecycleSnapshots_SelectedByMode(t *testing.T) {
	cfg := snapshotsCfg(
		snapEntry{name: "z", onStop: true},
		snapEntry{name: "both", onStop: true, onTeardown: true},
		snapEntry{name: "td", onTeardown: true},
		snapEntry{name: "none"},
	)
	cfg.Snapshots.Set("unset", schema.Snapshot{})

	assert.Equal(t, []string{"z", "both"}, lifecycleSnapshots(cfg, false))
	assert.Equal(t, []string{"both", "td"}, lifecycleSnapshots(cfg, true))
}

// A failed start's rollback runs the first steps of the teardown tail,
// from the same list, under the project lock, and none of the rest.
func TestStartRollback_UsesSharedSteps(t *testing.T) {
	f := newStartFixture(t)
	f.guest.onScript = failRunUser
	var steps []stopStep
	for _, label := range []string{"a", "b", "c", "d", "e"} {
		steps = append(steps, stopStep{label: label, run: func(ctx context.Context, _ string) error {
			assert.True(t, f.ops.holdsLock(), "step %s runs under the project lock", label)
			f.ops.record(ctx, "shared:"+label)
			return nil
		}})
	}
	f.ops.destroySteps = steps

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	calls := f.log.list()
	assert.Equal(t, []string{"flushProject(teardown)", "shared:a", "shared:b", "shared:c", "shared:d"}, calls[len(calls)-5:])
	assert.NotContains(t, calls, "shared:e")
	assert.False(t, f.ops.holdsLock())
}

// realDestroyOps is ProjectOps over routes (nil: none) and a tart that
// lists no VM and says any VM it is asked to delete does not exist, with
// no mutagen session and no VM process: everything the teardown removes
// is already gone.
func realDestroyOps(t *testing.T, routes *route.Routes) *ProjectOps {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "tart-fake")
	script := "#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\n  delete) " + tartDeleteSaysAbsent + " ;;\nesac\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin

	origStopPhase := mutagenStopPhaseFn
	t.Cleanup(func() { mutagenStopPhaseFn = origStopPhase })
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	origStopProcess := stopVMProcessFn
	t.Cleanup(func() { stopVMProcessFn = origStopProcess })
	stopVMProcessFn = func(context.Context, *supervisor.Supervisor, vmStopper, string) error { return nil }
	useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"sync list": "[]\n"}})

	return NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, routes, NewStateCache(), nil)
}

func runRealDestroy(t *testing.T, ops *ProjectOps) {
	t.Helper()
	var warnings []string
	done, interrupted, err := runSteps(context.Background(), stopTestProject, ops.destroyProjectSteps(),
		func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Minute)
		},
		func(string) {}, func(text string) { warnings = append(warnings, text) })
	require.NoError(t, err)
	assert.False(t, interrupted)
	assert.Equal(t, destroyLabels(), done)
	assert.Empty(t, warnings)
}

// Every step of the teardown tail succeeds when what it removes is
// already gone, so a teardown cut short can always be run again; and
// it leaves the project's user data alone.
func TestDestroyProjectSteps_RerunWhenEverythingIsGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ops := realDestroyOps(t, nil)

	require.NoError(t, WriteStateSnapshot(identity.Prod, stopTestProject, StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: stopTestProject}}}))
	require.NoError(t, WriteLastStart(identity.Prod, stopTestProject, wire.LastStart{State: "succeeded", StartedAt: time.Now().UTC()}))
	_, err := sshkeys.EnsureProjectKeypair(identity.Prod, stopTestProject)
	require.NoError(t, err)
	artifacts := perProjectArtifactPaths(identity.Prod, stopTestProject)
	require.Len(t, artifacts, 3)
	for _, path := range artifacts {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	}
	volume := filepath.Join(identity.Prod.RuntimeDir(), "volumes", stopTestProject, "claude", "keep-me.json")
	secret := filepath.Join(identity.Prod.SecretsDir(), stopTestProject, "api_key")
	for _, path := range []string{volume, secret} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	}

	runRealDestroy(t, ops)

	baseline, err := ReadStateSnapshot(identity.Prod, stopTestProject)
	require.NoError(t, err)
	assert.Nil(t, baseline)
	ls, err := ReadLastStart(identity.Prod, stopTestProject)
	require.NoError(t, err)
	assert.Nil(t, ls)
	assert.NoDirExists(t, sshkeys.ProjectDir(identity.Prod, stopTestProject))
	for _, path := range artifacts {
		assert.NoFileExists(t, path)
	}
	assert.FileExists(t, volume, "volumes survive a teardown")
	assert.FileExists(t, secret, "secrets survive a teardown")

	runRealDestroy(t, ops)
}

// A leftover file the teardown cannot remove is a warning, not a
// failure: the VM is already gone.
func TestReapPerProjectArtifacts_FailureIsAWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	paths := perProjectArtifactPaths(identity.Prod, stopTestProject)
	vmDir := paths[2]
	require.NoError(t, os.MkdirAll(filepath.Join(vmDir, "disk"), 0o700))
	require.NoError(t, os.Chmod(vmDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(vmDir, 0o700) })

	err := reapPerProjectArtifacts(identity.Prod, stopTestProject)

	var warnings *stepWarnings
	require.ErrorAs(t, err, &warnings)
	require.Len(t, warnings.texts, 1)
	assert.Contains(t, warnings.texts[0], "remove "+vmDir)

	done, _, runErr := runSteps(context.Background(), stopTestProject,
		[]stopStep{{label: "removing leftover files", run: func(context.Context, string) error { return err }}},
		func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		func(string) {}, func(string) {})
	assert.NoError(t, runErr)
	assert.Equal(t, []string{"removing leftover files"}, done)
}

// A teardown's session termination acts on its daemon's identity: an e2e
// teardown removes the e2e slot's session configs and never the prod
// slot's.
func TestTerminateSessions_UsesTheDaemonsIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useFakeExec(t, fakeExecSpec{Stdout: map[string]string{"sync list": "[]\n"}})
	paths := map[string]string{}
	for _, ident := range []identity.Config{identity.E2E, identity.Prod} {
		path := mutagen.ConfigFilePath(filepath.Join(ident.RuntimeDir(), "mutagen", "sessions"), stopTestProject, "app")
		require.NoError(t, mutagen.WriteConfigFile(path, mutagen.ComposeConfig(nil)))
		paths[ident.Name] = path
	}

	require.NoError(t, (&ProjectOps{cfg: identity.E2E}).terminateSessions(t.Context(), stopTestProject))

	assert.NoFileExists(t, paths[identity.E2E.Name])
	assert.FileExists(t, paths[identity.Prod.Name])
}

// A step's warning reaches the daemon's error log while the CLI is
// still there to see it on its stream: it is a failure the teardown
// went on past.
func TestStopProject_WarningIsLoggedAsAFailure(t *testing.T) {
	logged := captureDaemonErrors(t)
	f := newStopFixture(t)
	f.ops.StepErr = map[string]error{"removing leftover files": &stepWarnings{texts: []string{"remove /x: permission denied"}}}

	events, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true})
	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	var warnings []string
	for _, ev := range events {
		if w := ev.GetWarning(); w != nil {
			warnings = append(warnings, w.GetText())
		}
	}
	assert.Equal(t, []string{"remove /x: permission denied"}, warnings)
	assert.Contains(t, logged.String(), "stop: proj: remove /x: permission denied (continuing)")
}
