package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/wire"
)

// updateStatusAllGolden rewrites the status/all proto golden from what
// the host answers: go test ./internal/host -run
// TestStatusAll_HostAnswerMatchesTheProtoGolden -update. Review the diff
// before committing it; the operator's /status/all golden is rendered
// from this file.
var updateStatusAllGolden = flag.Bool("update", false, "rewrite the status/all proto golden from the host's answer")

// statusAllProtoGolden is the host's StatusAll answer for
// statusAllFixture. The operator's TestStatusAll_JSONMatchesTodaysShape
// reads it by the same path.
const statusAllProtoGolden = "../hostapi/testdata/status_all.proto.json"

// The host's StatusAll for statusAllFixture is exactly the proto golden
// the operator's /status/all golden is rendered from.
func TestStatusAll_HostAnswerMatchesTheProtoGolden(t *testing.T) {
	cache, tr, starts := statusAllFixture(t)
	resp, err := statusAllHost(t, cache, tr, starts).StatusAll(t.Context(), &hostv1.StatusAllRequest{})
	require.NoError(t, err)

	got := statusAllProtoJSON(t, resp)
	if *updateStatusAllGolden {
		require.NoError(t, os.WriteFile(statusAllProtoGolden, got, 0o644))
		return
	}
	golden, err := os.ReadFile(statusAllProtoGolden)
	require.NoError(t, err)
	assert.Equal(t, string(golden), string(got))
}

// statusAllProtoJSON is resp as the proto golden holds it. protojson
// varies its whitespace from one build to the next on purpose, so its
// output is re-indented with encoding/json, whose layout is fixed.
func statusAllProtoJSON(t *testing.T, resp *hostv1.StatusAllResponse) []byte {
	t.Helper()
	b, err := protojson.MarshalOptions{Multiline: true, Indent: "  ", EmitUnpopulated: false}.Marshal(resp)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, json.Indent(&out, b, "", "  "))
	out.WriteByte('\n')
	return out.Bytes()
}

// statusAllFixture is the host state the status/all goldens are
// captured from: a running project with mutagen sessions and a rebind
// report, a stopped one whose iron-proxy lost a port, a start with no
// cache row, and an orphan whose name sorts first but is listed last.
// It sets HOME. The daemon stamps a port clash in local time, while it
// records starts in UTC; TestMain sets the local zone, testLocalZone,
// which is not UTC.
func statusAllFixture(t *testing.T) (*StateCache, TartLister, *StartStopRegistry) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(90 * time.Second)
	approvedSince := startedAt.Add(-time.Hour)

	cache := NewStateCache()
	cache.AddProject("alpha")
	cache.SetVMState("alpha", VMRunning)
	cache.SetMacCwd("alpha", "/Users/dev/alpha")
	cache.SetIronProxyHealth("alpha", wire.ProxyHealth{Status: wire.ProxyOK, Rebind: &wire.RebindReport{State: wire.RebindFailed, Attempts: 3, LastError: "bind 10.0.0.2:443: address already in use"}})
	cache.SetProxyListenerHealth("alpha", true)
	cache.SetApproveState("alpha", ApproveStateSummary{Diverged: true})
	cache.SetMutagenSessionHealth("alpha", "config-sync", MutagenSessionHealth{State: wire.MutagenOK})
	cache.SetMutagenSessionHealth("alpha", "code", MutagenSessionHealth{State: wire.MutagenDegraded, Reason: "conflicts", Conflicts: 2})
	stage, errText := "provision", "apt-get exited 100"
	require.NoError(t, WriteLastStart(identity.Prod, "alpha", wire.LastStart{State: "failed", Stage: &stage, Error: &errText, StartedAt: startedAt, FinishedAt: &finishedAt}))

	cache.AddProject("bravo")
	cache.SetVMState("bravo", VMStopped)
	cache.SetIronProxyHealth("bravo", wire.ProxyHealth{Status: wire.ProxyMissing, NeedsSecrets: true, PortClash: &wire.IronProxyPortClash{
		Listener: "HTTPS", Proto: "tcp", Addr: "10.0.0.3:443", SeenAt: time.Date(2026, 12, 3, 3, 0, 0, 123456789, testLocalZone)}})
	cache.SetApproveState("bravo", ApproveStateSummary{ApprovedSince: &approvedSince})

	booting := "boot"
	require.NoError(t, WriteLastStart(identity.Prod, "delta", wire.LastStart{State: "running", Stage: &booting, StartedAt: startedAt}))
	starts := &StartStopRegistry{}
	require.NoError(t, starts.beginStart("delta", func() {}, noRecord))

	seedIronProxyConfig(t, "a-lost")
	tr := staticTartList{vms: []tart.VM{{Name: "alpha", Running: true}, {Name: "a-lost", Running: true}}}
	return cache, tr, starts
}

// statusAllHost is a host answering StatusAll from cache, with tr's VMs
// and starts' running starts, under identity.Prod.
func statusAllHost(t *testing.T, cache *StateCache, tr TartLister, starts *StartStopRegistry) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{
		statusAll: &statusAllReader{ident: identity.Prod, vms: tr, cache: cache, starts: starts},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// statusAllOf is the host's StatusAll answer for cache, with no VMs
// listed and no start running, by project name.
func statusAllOf(t *testing.T, cache *StateCache, starts *StartStopRegistry) map[string]*hostv1.ProjectSummary {
	t.Helper()
	resp, err := statusAllHost(t, cache, staticTartList{}, starts).StatusAll(t.Context(), &hostv1.StatusAllRequest{})
	require.NoError(t, err)
	byName := map[string]*hostv1.ProjectSummary{}
	for _, p := range resp.GetProjects() {
		byName[p.GetName()] = p
	}
	require.Len(t, byName, len(resp.GetProjects()), "a project is listed twice")
	return byName
}

func TestStatusAll_RunningWithMissingProxyAndStopped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("running-proj")
	cache.SetVMState("running-proj", VMRunning)
	cache.SetIronProxyHealth("running-proj", wire.ProxyHealth{Status: wire.ProxyMissing})
	cache.AddProject("stopped-proj")
	cache.SetVMState("stopped-proj", VMStopped)

	got := statusAllOf(t, cache, &StartStopRegistry{})

	require.Len(t, got, 2)
	assert.True(t, got["running-proj"].GetVmRunning())
	assert.Equal(t, string(wire.ProxyMissing), got["running-proj"].GetProxy().GetStatus())
	assert.False(t, got["stopped-proj"].GetVmRunning())
}

// A project that never had a sync session observed carries no mutagen
// health at all.
func TestStatusAll_MutagenHealth_UnsetWhenNeverObserved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("untracked-proj")
	cache.SetVMState("untracked-proj", VMRunning)

	got := statusAllOf(t, cache, &StartStopRegistry{})

	require.Contains(t, got, "untracked-proj")
	assert.Nil(t, got["untracked-proj"].MutagenHealth)
}

// Each session carries its own state, a reason only when it has one,
// and the project a hint naming the degraded session.
func TestStatusAll_MutagenHealth_StructuredPerSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("pieceworks")
	cache.SetVMState("pieceworks", VMRunning)
	cache.SetMutagenSessionHealth("pieceworks", "config-sync", MutagenSessionHealth{State: wire.MutagenOK})
	cache.SetMutagenSessionHealth("pieceworks", "code", MutagenSessionHealth{
		State: wire.MutagenDegraded, Reason: "conflicts", Conflicts: 3,
	})

	mh := statusAllOf(t, cache, &StartStopRegistry{})["pieceworks"].GetMutagenHealth()

	require.NotNil(t, mh)
	assert.Equal(t, string(wire.MutagenDegraded), mh.GetState())
	assert.Equal(t, "run `mutagen sync list devm-pieceworks-code` to review", mh.GetHint())
	ok := mh.GetSessions()["config-sync"]
	require.NotNil(t, ok)
	assert.Equal(t, string(wire.MutagenOK), ok.GetState())
	assert.Nil(t, ok.Reason)
	assert.Zero(t, ok.GetConflicts())
	degraded := mh.GetSessions()["code"]
	require.NotNil(t, degraded)
	assert.Equal(t, string(wire.MutagenDegraded), degraded.GetState())
	assert.Equal(t, "conflicts", degraded.GetReason())
	assert.EqualValues(t, 3, degraded.GetConflicts())
}

func TestStatusAll_NoCacheRows_NoProjects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	assert.Empty(t, statusAllOf(t, NewStateCache(), &StartStopRegistry{}))
}

type erroringTartLister struct{}

func (erroringTartLister) List(ctx context.Context) ([]tart.VM, error) {
	return nil, errors.New("tart list failed")
}

// A VM listing that fails fails StatusAll with its reason.
func TestStatusAll_TartFailureIsInternal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_, err := statusAllHost(t, NewStateCache(), erroringTartLister{}, &StartStopRegistry{}).StatusAll(t.Context(), &hostv1.StatusAllRequest{})
	requireStatus(t, err, codes.Internal, "status all: tart list: tart list failed")
}

func TestStatusAll_IncludesMacCwd(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", "/Users/foo/bar")
	cache.SetVMState("proj", VMRunning)

	p := statusAllOf(t, cache, &StartStopRegistry{})["proj"]

	require.NotNil(t, p.MacCwd)
	assert.Equal(t, "/Users/foo/bar", p.GetMacCwd())
}

func TestStatusAll_IncludesApproveState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetApproveState("proj", ApproveStateSummary{Diverged: true})

	p := statusAllOf(t, cache, &StartStopRegistry{})["proj"]

	require.NotNil(t, p.ApproveDiverged)
	assert.True(t, p.GetApproveDiverged())
}

func TestStatusAll_MacCwdAndApproveState_UnsetWhenUnset(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetVMState("proj", VMRunning)

	p := statusAllOf(t, cache, &StartStopRegistry{})["proj"]

	require.NotNil(t, p)
	assert.Nil(t, p.MacCwd)
	assert.Nil(t, p.ApproveDiverged)
}

// Each summary carries the project's last-start record, none for a
// project with no record, and one unreadable record drops only that
// summary's last start rather than failing StatusAll for every project.
func TestStatusAll_IncludesLastStart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	for _, p := range []string{"failed-proj", "running-proj", "never-proj", "broken-proj"} {
		cache.AddProject(p)
	}
	stage, errText := "provision", "apt-get exited 100"
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(time.Minute)
	require.NoError(t, WriteLastStart(identity.Prod, "failed-proj", wire.LastStart{
		State: "failed", Stage: &stage, Error: &errText, StartedAt: startedAt, FinishedAt: &finishedAt}))
	require.NoError(t, WriteLastStart(identity.Prod, "running-proj", wire.LastStart{State: "running", StartedAt: startedAt}))
	require.NoError(t, WriteLastStart(identity.Prod, "broken-proj", wire.LastStart{State: "running", StartedAt: startedAt}))
	brokenPath, err := lastStartPath(identity.Prod, "broken-proj")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(brokenPath, []byte("{not json"), 0o644))
	starts := &StartStopRegistry{}
	require.NoError(t, starts.beginStart("running-proj", func() {}, noRecord))

	got := statusAllOf(t, cache, starts)

	require.Len(t, got, 4)
	failed := got["failed-proj"].GetLastStart()
	require.NotNil(t, failed)
	assert.Equal(t, "failed", failed.GetState())
	assert.Equal(t, "provision", failed.GetStage())
	assert.Equal(t, "apt-get exited 100", failed.GetError())
	assert.Equal(t, startedAt, failed.GetStartedAt().AsTime())
	require.NotNil(t, failed.FinishedAt)
	assert.Equal(t, finishedAt, failed.GetFinishedAt().AsTime())
	running := got["running-proj"].GetLastStart()
	require.NotNil(t, running)
	assert.Equal(t, "running", running.GetState())
	assert.Nil(t, running.Stage)
	assert.Nil(t, running.Error)
	assert.Equal(t, startedAt, running.GetStartedAt().AsTime())
	assert.Nil(t, running.FinishedAt)
	assert.Nil(t, got["never-proj"].LastStart)
	assert.Nil(t, got["broken-proj"].LastStart)
}

// A project whose start has not yet reached VM boot (a last-start
// record, no cache row) gets a summary carrying its last start, while a
// project with neither gets none.
func TestStatusAll_ShowsAStartWithNoCacheRow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	require.NoError(t, WriteLastStart(identity.Prod, "first-start", wire.LastStart{State: "running", StartedAt: startedAt}))
	// A runtime dir with no last-start record.
	require.NoError(t, os.MkdirAll(filepath.Join(identity.Prod.RuntimeDir(), "no-record"), 0o755))
	starts := &StartStopRegistry{}
	require.NoError(t, starts.beginStart("first-start", func() {}, noRecord))

	got := statusAllOf(t, NewStateCache(), starts)

	require.Len(t, got, 1)
	p := got["first-start"]
	require.NotNil(t, p)
	assert.False(t, p.GetVmRunning())
	require.NotNil(t, p.GetLastStart())
	assert.Equal(t, "running", p.GetLastStart().GetState())
}

// A project that has a summary from its last start is not listed again
// as an orphan, as a first-start VM with devm sidecars and no baseline
// would be.
func TestStatusAll_ListsAStartingProjectOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, WriteLastStart(identity.Prod, "first-start", wire.LastStart{State: "running", StartedAt: time.Now().UTC()}))
	seedIronProxyConfig(t, "first-start")
	seedIronProxyConfig(t, "lost")
	tr := staticTartList{vms: []tart.VM{{Name: "first-start", Running: true}, {Name: "lost", Running: true}}}

	resp, err := statusAllHost(t, NewStateCache(), tr, &StartStopRegistry{}).StatusAll(t.Context(), &hostv1.StatusAllRequest{})
	require.NoError(t, err)

	rows := resp.GetProjects()
	require.Len(t, rows, 2)
	assert.Equal(t, "first-start", rows[0].GetName())
	assert.False(t, rows[0].GetOrphaned())
	assert.Equal(t, "lost", rows[1].GetName())
	assert.True(t, rows[1].GetOrphaned())
}

// A "running" record with no start running is a start whose result
// could not be recorded. It is shown as the failed start it is, so
// nothing waits on or refuses for a start that has ended.
func TestStatusAll_ReportsAnUnrecordedResultAsFailed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stage := "provisioning"
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	require.NoError(t, WriteLastStart(identity.Prod, "lost", wire.LastStart{State: "running", Stage: &stage, StartedAt: startedAt}))

	got := statusAllOf(t, NewStateCache(), &StartStopRegistry{})

	require.Len(t, got, 1)
	ls := got["lost"].GetLastStart()
	require.NotNil(t, ls)
	assert.Equal(t, "failed", ls.GetState())
	require.NotNil(t, ls.Stage)
	assert.Equal(t, "provisioning", ls.GetStage())
	require.NotNil(t, ls.Error)
	assert.Equal(t, "the start's result was not recorded", ls.GetError())
}

// A project's own listener health and rebind outcome reach its summary.
func TestStatusAll_CarriesTheHostsListenerHealth(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache := NewStateCache()
	cache.AddProject("p")
	cache.SetVMState("p", VMRunning)
	cache.SetProxyListenerHealth("p", true)
	cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK, Rebind: &wire.RebindReport{State: wire.RebindOK, Attempts: 1}})
	cache.AddProject("q")
	cache.SetVMState("q", VMRunning)

	got := statusAllOf(t, cache, &StartStopRegistry{})

	assert.True(t, got["p"].GetProxyListenerHealth())
	rebind := got["p"].GetProxy().GetRebind()
	require.NotNil(t, rebind)
	assert.Equal(t, string(wire.RebindOK), rebind.GetState())
	assert.EqualValues(t, 1, rebind.GetAttempts())
	assert.Nil(t, rebind.LastError)
	assert.False(t, got["q"].GetProxyListenerHealth())
	assert.Nil(t, got["q"].GetProxy().GetRebind())
}
