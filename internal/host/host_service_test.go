package host

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// observedHostService hands the test each StartProject call's server-side
// stream context, so a test can wait until the server has seen its
// stream end, and says when each call has returned. A call that ran a
// start returns only once the start has ended: its record is final and
// the registry has let it go.
type observedHostService struct {
	*hostService
	streamCtx chan context.Context
	returned  chan struct{}
}

func (o observedHostService) StartProject(req *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	o.streamCtx <- stream.Context()
	defer func() { o.returned <- struct{}{} }()
	return o.hostService.StartProject(req, stream)
}

type hostServiceFixture struct {
	*startFixture
	reg       *StartStopRegistry
	client    hostv1.HostServiceClient
	streamCtx chan context.Context
	returned  chan struct{}
}

func newHostServiceFixture(t *testing.T) *hostServiceFixture {
	t.Helper()
	f := newStartFixture(t)
	reg := &StartStopRegistry{}
	streamCtx := make(chan context.Context, 2)
	returned := make(chan struct{}, 8)
	svc := observedHostService{
		hostService: &hostService{reg: reg, runner: f.runner, watch: newTestHub()},
		streamCtx:   streamCtx,
		returned:    returned,
	}
	client, closeFn, err := Dial(svc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })
	return &hostServiceFixture{startFixture: f, reg: reg, client: client, streamCtx: streamCtx, returned: returned}
}

func readLastStart(t *testing.T, f *hostServiceFixture) wire.LastStart {
	t.Helper()
	ls, err := ReadLastStart(f.ident, startTestProject)
	require.NoError(t, err)
	require.NotNil(t, ls)
	return *ls
}

// blockScript makes the RunUser script signal entered, then wait for
// release, and fail if the start's own context ended meanwhile.
func blockScript(f *hostServiceFixture) (entered chan struct{}, release chan struct{}) {
	entered = make(chan struct{})
	release = make(chan struct{})
	f.guest.onScript = func(ctx context.Context, phase string, _ guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		close(entered)
		<-release
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		return 0, nil
	}
	return entered, release
}

// A stream that ends for any reason other than CancelStart leaves the
// start running to the end.
func TestHostServiceStreamEndDoesNotCancel(t *testing.T) {
	f := newHostServiceFixture(t)
	entered, release := blockScript(f)

	ctx, cancel := context.WithCancel(t.Context())
	_, err := f.client.StartProject(ctx, f.req)
	require.NoError(t, err)
	serverCtx := <-f.streamCtx
	<-entered

	cancel()
	<-serverCtx.Done()

	close(release)
	<-f.returned

	ls := readLastStart(t, f)
	assert.Equal(t, "succeeded", ls.State)
	assert.Nil(t, ls.Error)
	assert.False(t, ls.StartedAt.IsZero())
	require.NotNil(t, ls.FinishedAt)
	assert.False(t, f.reg.startActive(startTestProject))
}

// The running record carries the step the start is on, so status can
// show where it is and a recovered start where it died.
func TestHostServiceRunningRecordCarriesTheStep(t *testing.T) {
	f := newHostServiceFixture(t)
	entered, release := blockScript(f)

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	<-entered

	ls := readLastStart(t, f)
	assert.Equal(t, "running", ls.State)
	require.NotNil(t, ls.Stage)
	assert.Equal(t, "provisioning", *ls.Stage)
	assert.False(t, ls.StartedAt.IsZero())
	assert.Nil(t, ls.FinishedAt)

	close(release)
	for {
		ev, err := stream.Recv()
		require.NoError(t, err)
		if ev.GetResult() != nil {
			break
		}
	}
	final := readLastStart(t, f)
	assert.Equal(t, "succeeded", final.State)
	assert.True(t, ls.StartedAt.Equal(final.StartedAt), "every write keeps the start's own time")
}

func TestHostServiceCancelStartCancels(t *testing.T) {
	f := newHostServiceFixture(t)
	f.ops.statusEntered = make(chan struct{})

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	<-f.ops.statusEntered
	assert.Equal(t, "running", readLastStart(t, f).State)

	_, err = f.client.CancelStart(t.Context(), &hostv1.CancelStartRequest{Project: startTestProject})
	require.NoError(t, err)

	var result *hostv1.StartResult
	for result == nil {
		ev, err := stream.Recv()
		require.NoError(t, err)
		result = ev.GetResult()
	}
	assert.Equal(t, hostv1.StartState_START_STATE_CANCELLED, result.GetState())

	// The result reaches the stream only once the start has ended.
	assert.False(t, f.reg.startActive(startTestProject))
	ls := readLastStart(t, f)
	assert.Equal(t, "cancelled", ls.State)
	require.NotNil(t, ls.Stage)
	assert.Equal(t, "starting up", *ls.Stage)
	require.NotNil(t, ls.Error)
	require.NotNil(t, ls.FinishedAt)
}

// A stream dropped while a cancelled start cleans up does not cut the
// cleanup short or lose its result.
func TestHostServiceCancelDuringCleanupStillFinishes(t *testing.T) {
	f := newHostServiceFixture(t)
	scriptEntered := make(chan struct{})
	f.guest.onScript = func(ctx context.Context, phase string, _ guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		close(scriptEntered)
		<-ctx.Done()
		return -1, ctx.Err()
	}
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	f.ops.onStop = func() {
		close(stopEntered)
		<-releaseStop
	}

	ctx, cancel := context.WithCancel(t.Context())
	_, err := f.client.StartProject(ctx, f.req)
	require.NoError(t, err)
	serverCtx := <-f.streamCtx
	<-scriptEntered

	_, err = f.client.CancelStart(t.Context(), &hostv1.CancelStartRequest{Project: startTestProject})
	require.NoError(t, err)
	<-stopEntered

	cancel()
	<-serverCtx.Done()
	close(releaseStop)
	<-f.returned

	ls := readLastStart(t, f)
	assert.Equal(t, "cancelled", ls.State)
	require.NotNil(t, ls.FinishedAt)
	assert.Contains(t, f.log.list(), "deleteVM", "the cleanup ran to the end")
}

func TestHostServiceSecondStartFailedPrecondition(t *testing.T) {
	f := newHostServiceFixture(t)
	f.ops.statusEntered = make(chan struct{})

	_, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	<-f.streamCtx
	<-f.ops.statusEntered
	first := readLastStart(t, f)

	second, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	<-f.streamCtx
	_, err = second.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.FailedPrecondition, st.Code())
	assert.Equal(t, "a start is already running for proj; `devm status` shows its progress, `devm stop` cancels it", st.Message())
	assert.Equal(t, first, readLastStart(t, f), "a refused start leaves the running start's record alone")

	<-f.returned // the refused call

	_, err = f.client.CancelStart(t.Context(), &hostv1.CancelStartRequest{Project: startTestProject})
	require.NoError(t, err)
	<-f.returned // the start's call
}

// A project name a mutagen session selector cannot carry is refused
// where the start enters, before anything is recorded or run.
func TestHostServiceRefusesANameASelectorCannotCarry(t *testing.T) {
	f := newHostServiceFixture(t)
	req := proto.Clone(f.req).(*hostv1.StartProjectRequest)
	req.Project = "proj,devm-entity=app"

	stream, err := f.client.StartProject(t.Context(), req)
	require.NoError(t, err)
	_, err = stream.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Contains(t, st.Message(), "invalid project name")
	assert.Empty(t, f.log.list(), "nothing ran")
	assert.False(t, f.reg.startActive(req.Project))
}

// A start with no Mac working directory is refused where it enters:
// the approval and folder checks would read a path relative to the
// daemon's own directory.
func TestHostServiceRefusesAnEmptyMacCwd(t *testing.T) {
	f := newHostServiceFixture(t)
	req := proto.Clone(f.req).(*hostv1.StartProjectRequest)
	req.MacCwd = ""

	stream, err := f.client.StartProject(t.Context(), req)
	require.NoError(t, err)
	_, err = stream.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Equal(t, "mac_cwd required", st.Message())
	assert.Empty(t, f.log.list(), "nothing ran")
	assert.False(t, f.reg.startActive(req.Project))
}

// A start with no address is refused where it enters: the operator
// always allocates one, and the host never picks its own.
func TestStart_EmptyAddressIsInvalidArgument(t *testing.T) {
	f := newHostServiceFixture(t)
	req := proto.Clone(f.req).(*hostv1.StartProjectRequest)
	req.ProjectIp = ""

	stream, err := f.client.StartProject(t.Context(), req)
	require.NoError(t, err)
	_, err = stream.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Equal(t, "project_ip required", st.Message())
	assert.NotNil(t, hostapi.SettledRevisionOf(err), "a refusal carries the settle revision")
	assert.Empty(t, f.log.list(), "nothing ran")
	assert.False(t, f.reg.startActive(req.Project))
}

// A start the host refuses as it enters carries the host's revision as
// the settle revision, as a start's result does.
func TestStart_RefusalCarriesTheSettleRevision(t *testing.T) {
	sf := newStartFixture(t)
	f := newWatchFixture(t)
	f.svc.reg = &StartStopRegistry{}
	f.svc.runner = sf.runner
	f.cache.AddProject("other")
	req := proto.Clone(sf.req).(*hostv1.StartProjectRequest)
	req.MacCwd = "relative"

	stream, err := f.client.StartProject(t.Context(), req)
	require.NoError(t, err)
	_, err = stream.Recv()

	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Equal(t, `mac_cwd "relative" is not an absolute path`, st.Message())
	settled := hostapi.SettledRevisionOf(err)
	require.NotNil(t, settled, "the refusal carries the settle revision: %v", err)
	assert.NotZero(t, *settled)
	assert.Equal(t, f.hub.revision(), *settled)
}

// The start's result carries the host's revision once the start's
// writes are published: at least the revision of the record its bind
// published.
func TestStart_ResultCarriesSettledRevision(t *testing.T) {
	sf := newStartFixture(t)
	f := newWatchFixture(t)
	f.svc.reg = &StartStopRegistry{}
	f.svc.runner = sf.runner
	sf.ops.onStartVM = func() {
		given := sf.ops.addresses()
		f.addrs.put(startTestProject, projectInfo{ProjectIP: given[len(given)-1]})
	}
	watch := f.watch(t)
	recvFullState(t, watch)

	stream, err := f.client.StartProject(t.Context(), sf.req)
	require.NoError(t, err)
	events := receiveAll(t, stream)

	res := events[len(events)-1].GetResult()
	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	var bound *hostv1.ProjectRecord
	for bound == nil {
		if rec := recvEvent(t, watch).GetProject(); rec.GetProject() == startTestProject && rec.GetAddressBound() {
			bound = rec
		}
	}
	assert.NotZero(t, bound.GetRevision())
	assert.Equal(t, f.hub.revision(), res.GetSettledRevision())
	assert.GreaterOrEqual(t, res.GetSettledRevision(), bound.GetRevision())
}

func TestHostServiceCancelWithoutStartNotFound(t *testing.T) {
	f := newHostServiceFixture(t)

	_, err := f.client.CancelStart(t.Context(), &hostv1.CancelStartRequest{Project: startTestProject})
	st := status.Convert(err)
	assert.Equal(t, codes.NotFound, st.Code())
	assert.Equal(t, "no start is running for proj", st.Message())
}

// readOnlyProjectDir makes the project's runtime dir unwritable, so no
// last-start record can be written into it, until the test ends.
func readOnlyProjectDir(t *testing.T, f *hostServiceFixture) string {
	t.Helper()
	dir := filepath.Join(f.ident.RuntimeDir(), startTestProject)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o755)) })
	return dir
}

// A start whose running record cannot be written does not run, and does
// not hold the project.
func TestHostServiceRunningRecordFailureRefusesStart(t *testing.T) {
	f := newHostServiceFixture(t)
	errs := captureDaemonErrors(t)
	readOnlyProjectDir(t, f)

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	_, err = stream.Recv()
	st := status.Convert(err)
	assert.Equal(t, codes.Internal, st.Code())
	assert.Contains(t, st.Message(), "record the start of proj")

	assert.False(t, f.reg.startActive(startTestProject))
	assert.Empty(t, f.log.list(), "the runner never ran")
	assert.Contains(t, errs.String(), "record the start of proj")
}

// A result that cannot be recorded is said on the stream, ahead of the
// result itself. A step that cannot be recorded does not stop the start.
func TestHostServiceResultRecordFailureWarns(t *testing.T) {
	f := newHostServiceFixture(t)
	errs := captureDaemonErrors(t)
	entered, release := blockScript(f)

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	<-entered
	dir := readOnlyProjectDir(t, f)
	close(release)

	var events []*hostv1.StartEvent
	for {
		ev, err := stream.Recv()
		require.NoError(t, err)
		events = append(events, ev)
		if ev.GetResult() != nil {
			break
		}
	}
	require.GreaterOrEqual(t, len(events), 2)
	assert.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, events[len(events)-1].GetResult().GetState())
	warning := events[len(events)-2].GetWarning()
	require.NotNil(t, warning, "a warning comes right before the result")
	assert.Contains(t, warning.GetText(), "could not record the result of this start in "+filepath.Join(dir, "last-start.json"))
	assert.Contains(t, errs.String(), "start: proj: record the result")
	assert.Contains(t, errs.String(), `start: proj: record the step "ready"`, "a step that cannot be recorded is logged, and the start goes on")
	assert.False(t, f.reg.startActive(startTestProject))
}

// receiveAll reads stream to its result.
func receiveAll(t *testing.T, stream hostv1.HostService_StartProjectClient) []*hostv1.StartEvent {
	t.Helper()
	var events []*hostv1.StartEvent
	for {
		ev, err := stream.Recv()
		require.NoError(t, err)
		events = append(events, ev)
		if ev.GetResult() != nil {
			return events
		}
	}
}

// Guest output and warnings that are not valid UTF-8 reach the stream
// with the bad bytes replaced, rather than cutting it off.
func TestHostServiceSendsInvalidUTF8AsReplacementCharacters(t *testing.T) {
	f := newHostServiceFixture(t)
	f.ops.warnings = []string{"route caf\xe9.proj.test is taken"}
	f.guest.onScript = func(_ context.Context, phase string, c guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		_, err := io.WriteString(c.Stdout, "caf\xe9\n")
		return 0, err
	}

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	events := receiveAll(t, stream)

	assert.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, events[len(events)-1].GetResult().GetState())
	var lines, warnings []string
	for _, ev := range events {
		if l := ev.GetLine(); l != nil {
			lines = append(lines, l.GetText())
		}
		if w := ev.GetWarning(); w != nil {
			warnings = append(warnings, w.GetText())
		}
	}
	assert.Contains(t, lines, "caf�")
	assert.Equal(t, []string{"route caf�.proj.test is taken"}, warnings)
}

// A failed start's error that is not valid UTF-8 still reaches the
// stream as its result.
func TestHostServiceSendsAnInvalidUTF8ErrorAsReplacementCharacters(t *testing.T) {
	f := newHostServiceFixture(t)
	f.ops.approvedErr = errors.New("devm.yaml: caf\xe9")

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	events := receiveAll(t, stream)

	res := events[len(events)-1].GetResult()
	assert.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	assert.Equal(t, "devm.yaml: caf�", res.GetError())
	assert.Equal(t, "starting up", res.GetStage())
}

// busyHost serves a host whose busy answer comes from reg, and returns
// a function asking it.
func busyHost(t *testing.T, reg *StartStopRegistry) func() *hostv1.ProjectsBusyResponse {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{reg: reg, watch: newTestHub()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return func() *hostv1.ProjectsBusyResponse {
		t.Helper()
		got, err := hc.ProjectsBusy(t.Context(), &hostv1.ProjectsBusyRequest{})
		require.NoError(t, err)
		return got
	}
}

func beginTestStart(t *testing.T, reg *StartStopRegistry, project string) {
	t.Helper()
	require.NoError(t, reg.beginStart(project, func() {}, func() error { return nil }))
}

func beginTestStop(t *testing.T, reg *StartStopRegistry, project string) {
	t.Helper()
	_, err := reg.beginStop(project, func() {})
	require.NoError(t, err)
}

// ProjectsBusy names every project whose start or stop runs, each list
// sorted.
func TestProjectsBusy_All(t *testing.T) {
	reg := &StartStopRegistry{}
	busy := busyHost(t, reg)

	got := busy()
	assert.Empty(t, got.GetStarting())
	assert.Empty(t, got.GetStopping())

	beginTestStart(t, reg, "zeta")
	beginTestStart(t, reg, "alpha")
	beginTestStart(t, reg, "mid")
	beginTestStop(t, reg, "yak")
	beginTestStop(t, reg, "bee")
	got = busy()
	assert.Equal(t, []string{"alpha", "mid", "zeta"}, got.GetStarting())
	assert.Equal(t, []string{"bee", "yak"}, got.GetStopping())

	reg.endStart("mid")
	reg.endStop("yak")
	got = busy()
	assert.Equal(t, []string{"alpha", "zeta"}, got.GetStarting())
	assert.Equal(t, []string{"bee"}, got.GetStopping())
}

// One project's broken on-disk state does not reach the busy answer: it
// comes from the running starts alone.
func TestProjectsBusy_IgnoresOnDiskState(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-starts-home-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	require.NoError(t, os.MkdirAll(StateDir(identity.Prod), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(StateDir(identity.Prod), "a.json"), []byte("{not json"), 0o644))
	_, err = ReadStateSnapshot(identity.Prod, "a")
	require.Error(t, err, "the test's baseline for a must be unreadable")
	lsPath, err := lastStartPath(identity.Prod, "a")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(lsPath), 0o755))
	require.NoError(t, os.WriteFile(lsPath, []byte("{not json"), 0o644))
	_, err = ReadLastStart(identity.Prod, "a")
	require.Error(t, err, "the test's last-start record for a must be unreadable")

	reg := &StartStopRegistry{}
	beginTestStart(t, reg, "b")
	assert.Equal(t, []string{"b"}, busyHost(t, reg)().GetStarting())
}
