package host

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// passthroughTest is a host serving the passthrough calls from
// identity.Prod's state under a fresh HOME, reached over the in-process
// connection (host) or called in process (svc). locks are the project
// locks it takes.
type passthroughTest struct {
	svc   *hostService
	host  hostv1.HostServiceClient
	locks *ProjectLocks
}

func newPassthroughTest(t *testing.T, project string) *passthroughTest {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	t.Cleanup(func() {
		egressPassthroughState.del(project)
		policyAuthority.SetMode(project, ModeRestricted)
	})

	locks := NewProjectLocks()
	svc := &hostService{
		reg:         &StartStopRegistry{},
		passthrough: &passthroughWindows{ident: identity.Prod, locks: locks},
	}
	hc, closeHost, err := Dial(svc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return &passthroughTest{svc: svc, host: hc, locks: locks}
}

// writePending records a guest's pending passthrough request for
// project and returns its ID.
func writePending(t *testing.T, project string, req PendingPassthroughRequest) string {
	t.Helper()
	req.Source = "guest"
	if req.Timestamp == "" {
		req.Timestamp = "2026-12-01T00:00:00Z"
	}
	require.NoError(t, WritePendingPassthrough(identity.Prod, project, req))
	pending, ok, err := ReadPendingPassthrough(identity.Prod, project)
	require.NoError(t, err)
	require.True(t, ok)
	return pending.ID
}

func requireStatus(t *testing.T, err error, code codes.Code, text string) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, code, status.Code(err), err.Error())
	assert.Equal(t, text, status.Convert(err).Message())
}

func TestPassthroughOpen_RequiresAPositiveDuration(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 0})
	requireStatus(t, err, codes.InvalidArgument,
		"duration_seconds required and must be positive — pass a duration to `devm passthrough open <duration>` (no default)")
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"), "a refused open flips nothing")
	_, open := egressPassthroughState.get("p")
	assert.False(t, open, "a refused open records no window")
}

func TestPassthroughOpen_FlipsTheAuthorityAndRenews(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	resp, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 3600})
	require.NoError(t, err)
	assert.False(t, resp.GetWasOpen())
	assert.EqualValues(t, 3600, resp.GetExpiresSeconds())
	assert.Equal(t, ModePassthrough, policyAuthority.modeFor("p"))
	first, ok := egressPassthroughState.get("p")
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(time.Hour), first.expiresAt, 5*time.Second)

	resp, err = pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 1})
	require.NoError(t, err)
	assert.True(t, resp.GetWasOpen(), "a second open renews the window")
	second, _ := egressPassthroughState.get("p")
	assert.True(t, second.expiresAt.Before(first.expiresAt), "the renewal replaces the deadline")
}

func TestPassthroughOpen_RejectsABadProject(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "../p", DurationSeconds: 60})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestPassthroughPending_NoneIsARefusal(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughPending(t.Context(), &hostv1.PassthroughPendingRequest{Project: "p"})
	requireStatus(t, err, codes.FailedPrecondition, `no pending passthrough request for "p"`)
}

func TestPassthroughPending_ShowsTheRequest(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	id := writePending(t, "p", PendingPassthroughRequest{Reason: "npm install", DurationSeconds: 300, Branch: "main"})
	resp, err := pt.host.PassthroughPending(t.Context(), &hostv1.PassthroughPendingRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, id, resp.GetRequestId())
	assert.Equal(t, "npm install", resp.GetReason())
	assert.EqualValues(t, 300, resp.GetDurationSeconds())
	assert.Equal(t, "main", resp.GetBranch())
	assert.Nil(t, resp.Cwd, "a request with no cwd leaves it unset")
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), resp.GetTimestamp().AsTime())
}

func TestPassthroughApprove_RefusesAChangedRequest(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	writePending(t, "p", PendingPassthroughRequest{Reason: "b", DurationSeconds: 900})
	_, err := pt.host.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p", RequestId: "a"})
	requireStatus(t, err, codes.FailedPrecondition,
		"the pending passthrough request for \"p\" changed after it was shown — run `devm passthrough approve` again to review the new one")

	st, err := pt.host.EgressStatus(t.Context(), &hostv1.EgressStatusRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, "restricted", st.GetPolicy())
	_, ok, err := ReadPendingPassthrough(identity.Prod, "p")
	require.NoError(t, err)
	assert.True(t, ok, "a refused approve leaves the new request pending")
}

func TestPassthroughApprove_OpensTheWindow(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	id := writePending(t, "p", PendingPassthroughRequest{Reason: "npm install", DurationSeconds: 300})
	resp, err := pt.host.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p", RequestId: id})
	require.NoError(t, err)
	assert.False(t, resp.GetWasOpen())
	assert.EqualValues(t, 300, resp.GetExpiresSeconds())
	assert.Equal(t, "npm install", resp.GetReason())
	assert.Equal(t, ModePassthrough, policyAuthority.modeFor("p"))
	_, ok, err := ReadPendingPassthrough(identity.Prod, "p")
	require.NoError(t, err)
	assert.False(t, ok, "approve consumes the pending request")
}

func TestPassthroughApprove_RequiresTheRequestID(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	writePending(t, "p", PendingPassthroughRequest{Reason: "x", DurationSeconds: 60})
	_, err := pt.host.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p"})
	requireStatus(t, err, codes.InvalidArgument, "request_id required — approve names the pending request it showed")
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
}

func TestPassthroughApprove_NoneIsARefusal(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p", RequestId: "a"})
	requireStatus(t, err, codes.FailedPrecondition, `no pending passthrough request for "p"`)
}

// A pending record on disk from before the cap is refused at approve.
func TestPassthroughApprove_RefusesAStoredDurationOverTheCap(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	id := writePending(t, "p", PendingPassthroughRequest{Reason: "x", DurationSeconds: 7200})
	_, err := pt.host.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p", RequestId: id})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, status.Convert(err).Message(), `pending passthrough request for "p": duration 2h0m0s exceeds`)
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
}

// whileLockHeld holds project's lock, runs call in the background until
// it waits for that lock, runs whileWaiting, then frees the lock and
// returns call's error.
func whileLockHeld(t *testing.T, pt *passthroughTest, project string, call func() error, whileWaiting func()) error {
	t.Helper()
	unlock := pt.locks.Lock(project)
	done := make(chan error, 1)
	go func() { done <- call() }()
	require.Eventually(t, func() bool { return pt.locks.entry(project).waiting.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the call waits for the project lock")
	whileWaiting()
	unlock()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not end once the lock was free")
		return nil
	}
}

// An approve whose caller gave up while it waited for the project lock
// (which a guest-requested bundle refresh can hold) opens nothing: the
// caller was told it failed.
func TestPassthroughApprove_CallerGoneWhileWaitingOpensNothing(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	id := writePending(t, "p", PendingPassthroughRequest{Reason: "x", DurationSeconds: 60})
	ctx, cancel := context.WithCancel(t.Context())
	err := whileLockHeld(t, pt, "p", func() error {
		_, err := pt.svc.PassthroughApprove(ctx, &hostv1.PassthroughApproveRequest{Project: "p", RequestId: id})
		return err
	}, cancel)
	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
	_, open := egressPassthroughState.get("p")
	assert.False(t, open)
	_, ok, err := ReadPendingPassthrough(identity.Prod, "p")
	require.NoError(t, err)
	assert.True(t, ok, "the request stays pending")
}

func TestPassthroughOpen_CallerGoneWhileWaitingOpensNothing(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	ctx, cancel := context.WithCancel(t.Context())
	err := whileLockHeld(t, pt, "p", func() error {
		_, err := pt.svc.PassthroughOpen(ctx, &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 60})
		return err
	}, cancel)
	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
	_, open := egressPassthroughState.get("p")
	assert.False(t, open)
}

// A caller still waiting when the lock frees gets its window.
func TestPassthroughApprove_WaitingCallerOpensOnceTheLockFrees(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	id := writePending(t, "p", PendingPassthroughRequest{Reason: "x", DurationSeconds: 60})
	err := whileLockHeld(t, pt, "p", func() error {
		_, err := pt.svc.PassthroughApprove(t.Context(), &hostv1.PassthroughApproveRequest{Project: "p", RequestId: id})
		return err
	}, func() {
		assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"), "nothing opens while the lock is held")
	})
	require.NoError(t, err)
	assert.Equal(t, ModePassthrough, policyAuthority.modeFor("p"))
}

func TestPassthroughOpen_WaitingCallerOpensOnceTheLockFrees(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	err := whileLockHeld(t, pt, "p", func() error {
		_, err := pt.svc.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 60})
		return err
	}, func() {
		assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"), "nothing opens while the lock is held")
	})
	require.NoError(t, err)
	assert.Equal(t, ModePassthrough, policyAuthority.modeFor("p"))
}

func TestPassthroughDeny_ClearsTheRequest(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	writePending(t, "p", PendingPassthroughRequest{Reason: "npm install", DurationSeconds: 60})
	resp, err := pt.host.PassthroughDeny(t.Context(), &hostv1.PassthroughDenyRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, "npm install", resp.GetReason())
	_, ok, err := ReadPendingPassthrough(identity.Prod, "p")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))

	_, err = pt.host.PassthroughDeny(t.Context(), &hostv1.PassthroughDenyRequest{Project: "p"})
	requireStatus(t, err, codes.FailedPrecondition, `no pending passthrough request for "p"`)
}

func TestPassthroughClose_IdempotentWhenClosed(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	resp, err := pt.host.PassthroughClose(t.Context(), &hostv1.PassthroughCloseRequest{Project: "p"})
	require.NoError(t, err)
	assert.False(t, resp.GetWasOpen())
}

func TestPassthroughClose_RestrictsAnOpenWindow(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 3600})
	require.NoError(t, err)
	resp, err := pt.host.PassthroughClose(t.Context(), &hostv1.PassthroughCloseRequest{Project: "p"})
	require.NoError(t, err)
	assert.True(t, resp.GetWasOpen())
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
	_, open := egressPassthroughState.get("p")
	assert.False(t, open)
}

// Closing a passthrough window never waits for the project lock, which
// a guest-requested bundle refresh can hold: `devm passthrough close`
// restricts egress at once.
func TestPassthroughClose_DoesNotWaitForTheProjectLock(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	_, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 3600})
	require.NoError(t, err)
	unlock := pt.locks.Lock("p")
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := pt.host.PassthroughClose(ctx, &hostv1.PassthroughCloseRequest{Project: "p"})
	require.NoError(t, err)
	assert.True(t, resp.GetWasOpen())
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"))
}

// A passthrough window expires on time while the project lock is held.
func TestPassthroughExpiry_DoesNotWaitForTheProjectLock(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	expired := make(chan string, 1)
	prev := passthroughExpired
	passthroughExpired = func(n string) { expired <- n }
	t.Cleanup(func() { passthroughExpired = prev })
	_, err := pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 1})
	require.NoError(t, err)
	unlock := pt.locks.Lock("p")
	defer unlock()

	select {
	case got := <-expired:
		assert.Equal(t, "p", got)
	case <-time.After(5 * time.Second):
		t.Fatal("the window did not close at its expiry")
	}
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor("p"), "the window closes at its expiry")
	_, open := egressPassthroughState.get("p")
	assert.False(t, open)
}

func TestEgressStatus_ReportsOpenWindow(t *testing.T) {
	pt := newPassthroughTest(t, "p")
	st, err := pt.host.EgressStatus(t.Context(), &hostv1.EgressStatusRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, "restricted", st.GetPolicy())
	assert.Nil(t, st.PassthroughExpiresAt, "no window: no expiry")

	_, err = pt.host.PassthroughOpen(t.Context(), &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 60})
	require.NoError(t, err)
	st, err = pt.host.EgressStatus(t.Context(), &hostv1.EgressStatusRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, "passthrough", st.GetPolicy())
	require.NotNil(t, st.PassthroughExpiresAt)
	assert.WithinDuration(t, time.Now().Add(time.Minute), st.GetPassthroughExpiresAt().AsTime(), 5*time.Second)

	_, err = pt.host.PassthroughClose(t.Context(), &hostv1.PassthroughCloseRequest{Project: "p"})
	require.NoError(t, err)
	st, err = pt.host.EgressStatus(t.Context(), &hostv1.EgressStatusRequest{Project: "p"})
	require.NoError(t, err)
	assert.Equal(t, "restricted", st.GetPolicy())
	assert.Nil(t, st.PassthroughExpiresAt, "a closed window has no expiry")
}

func TestDenials_SortedByCountDesc(t *testing.T) {
	const project = "denials-sorted"
	pt := newPassthroughTest(t, project)
	t.Cleanup(func() { policyAuthority.denials.clearProject(project) })
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	policyAuthority.denials.Record(project, "once.example", "/", "GET", first)
	policyAuthority.denials.Record(project, "twice.example", "/a", "GET", first)
	policyAuthority.denials.Record(project, "twice.example", "/a", "POST", first.Add(time.Minute))

	resp, err := pt.host.Denials(t.Context(), &hostv1.DenialsRequest{Project: project})
	require.NoError(t, err)
	got := resp.GetDenials()
	require.Len(t, got, 2)
	assert.Equal(t, "twice.example", got[0].GetHost())
	assert.Equal(t, "/a", got[0].GetPath())
	assert.Equal(t, "POST", got[0].GetMethod())
	assert.EqualValues(t, 2, got[0].GetCount())
	assert.Equal(t, first, got[0].GetFirstSeen().AsTime())
	assert.Equal(t, first.Add(time.Minute), got[0].GetLastSeen().AsTime())
	assert.Equal(t, "once.example", got[1].GetHost())
	assert.EqualValues(t, 1, got[1].GetCount())
}
