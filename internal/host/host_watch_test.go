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
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// watchFixture is a host whose Watch reports a cache, route table and
// address store of its own.
type watchFixture struct {
	cache  *StateCache
	routes *route.Routes
	addrs  *projectInfoStore
	hub    *watchHub
	svc    *hostService
	client hostv1.HostServiceClient
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	f := &watchFixture{cache: NewStateCache(), routes: route.New(identity.Prod.TLD), addrs: newIronProxyStore()}
	f.hub = watchStores(f.cache, f.routes, f.addrs)
	f.svc = &hostService{watch: f.hub}
	client, closeFn, err := Dial(f.svc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })
	f.client = client
	return f
}

// newTestHub is a hub of empty stores of its own, for a host whose
// calls only read its revision.
func newTestHub() *watchHub {
	return watchStores(NewStateCache(), route.New(identity.Prod.TLD), newIronProxyStore())
}

func (f *watchFixture) watch(t *testing.T) hostv1.HostService_WatchClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := f.client.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	return stream
}

func recvEvent(t *testing.T, stream hostv1.HostService_WatchClient) *hostv1.WatchEvent {
	t.Helper()
	ev, err := stream.Recv()
	require.NoError(t, err)
	return ev
}

// recvFullState reads the events up to synced and returns the records
// by project.
func recvFullState(t *testing.T, stream hostv1.HostService_WatchClient) map[string]*hostv1.ProjectRecord {
	t.Helper()
	out := map[string]*hostv1.ProjectRecord{}
	for {
		ev := recvEvent(t, stream)
		if ev.GetSynced() != nil {
			return out
		}
		rec := ev.GetProject()
		require.NotNil(t, rec, "before synced the host sends only records: %v", ev)
		out[rec.GetProject()] = rec
	}
}

func TestWatch_SendsFullStateThenSyncedThenChanges(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p1")
	f.cache.SetVMState("p1", VMRunning)
	f.cache.AddProject("p2")
	f.addrs.put("p2", projectInfo{ProjectIP: "127.42.0.9"})
	stream := f.watch(t)

	var names []string
	for range 2 {
		rec := recvEvent(t, stream).GetProject()
		require.NotNil(t, rec)
		names = append(names, rec.GetProject())
		switch rec.GetProject() {
		case "p1":
			assert.True(t, rec.GetVmRunning())
			assert.False(t, rec.GetAddressBound())
		case "p2":
			assert.False(t, rec.GetVmRunning())
			assert.True(t, rec.GetAddressBound())
		}
	}
	assert.ElementsMatch(t, []string{"p1", "p2"}, names)
	require.NotNil(t, recvEvent(t, stream).GetSynced(), "the full state ends with synced")

	require.NoError(t, f.routes.Apply("p2", []route.Route{{Hostname: "web.p2.test", BackendHost: "127.42.0.9", BackendPort: 8080, Project: "p2"}}))
	f.cache.SetVMState("p1", VMStopped)

	rec := recvEvent(t, stream).GetProject()
	require.NotNil(t, rec)
	assert.Equal(t, "p2", rec.GetProject())
	require.Len(t, rec.GetRouteSet().GetRoutes(), 1)
	assert.Equal(t, "web.p2.test", rec.GetRouteSet().GetRoutes()[0].GetHostname())
	assert.Equal(t, "127.42.0.9", rec.GetRouteSet().GetRoutes()[0].GetBackendHost())
	assert.Equal(t, int32(8080), rec.GetRouteSet().GetRoutes()[0].GetBackendPort())
	next := recvEvent(t, stream).GetProject()
	require.NotNil(t, next)
	assert.Equal(t, "p1", next.GetProject(), "the route change sent exactly one record")
}

func TestWatch_UnchangedRecordIsNotResent(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p1")
	stream := f.watch(t)
	recvFullState(t, stream)

	f.cache.TouchProjectReconciled("p1")
	f.cache.SetVMState("p1", VMRunning)

	rec := recvEvent(t, stream).GetProject()
	require.NotNil(t, rec)
	assert.True(t, rec.GetVmRunning(), "the write that changed nothing in the record sent nothing")
}

func TestWatch_ProjectGone(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p1")
	f.cache.SetIronProxyHealth("p1", wire.ProxyHealth{Status: wire.ProxyMissing})
	require.NoError(t, f.routes.Apply("p1", []route.Route{{Hostname: "web.p1.test", BackendHost: "127.42.0.3", BackendPort: 80, Project: "p1"}}))
	f.addrs.put("p1", projectInfo{ProjectIP: "127.42.0.3"})
	stream := f.watch(t)
	full := recvFullState(t, stream)
	require.Contains(t, full, "p1")
	assert.Equal(t, "missing", full["p1"].GetIronProxyHealth().GetStatus())

	f.cache.RemoveProject("p1")
	rec := recvEvent(t, stream).GetProject()
	require.NotNil(t, rec)
	assert.Nil(t, rec.IronProxyHealth, "a project with no cache row has no health")
	f.routes.Remove("p1")
	rec = recvEvent(t, stream).GetProject()
	require.NotNil(t, rec)
	assert.Nil(t, rec.RouteSet, "a project with no routes left has no route set")
	f.addrs.del("p1")
	assert.Equal(t, "p1", recvEvent(t, stream).GetProjectGone().GetProject())
}

// Every event the hub publishes, for any project, is stamped with the
// next revision; a write that changes no record publishes nothing and
// takes none. The full state's synced carries the revision it is as of,
// and the hub reports the latest revision it published.
func TestWatch_StampsRevisions(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p1")
	f.addrs.put("p2", projectInfo{ProjectIP: "127.42.0.9"})
	stream := f.watch(t)
	full := map[string]uint64{}
	for {
		ev := recvEvent(t, stream)
		if s := ev.GetSynced(); s != nil {
			assert.Equal(t, uint64(2), s.GetRevision())
			break
		}
		full[ev.GetProject().GetProject()] = ev.GetProject().GetRevision()
	}
	assert.Equal(t, map[string]uint64{"p1": 1, "p2": 2}, full)

	f.cache.TouchProjectReconciled("p1")
	f.cache.SetVMState("p1", VMRunning)
	assert.Equal(t, uint64(3), recvEvent(t, stream).GetProject().GetRevision(), "the write that changed no record took no revision")
	f.addrs.del("p2")
	gone := recvEvent(t, stream).GetProjectGone()
	assert.Equal(t, "p2", gone.GetProject())
	assert.Equal(t, uint64(4), gone.GetRevision())
	assert.Equal(t, uint64(4), f.hub.revision())
}

// stuckWatchStream is a Watch stream whose sends block until released,
// as a send does when the operator stops reading.
type stuckWatchStream struct {
	hostv1.HostService_WatchServer
	ctx     context.Context
	entered chan struct{}
	release chan struct{}
}

func (s *stuckWatchStream) Context() context.Context { return s.ctx }

func (s *stuckWatchStream) Send(*hostv1.WatchEvent) error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return nil
}

func TestWatch_StuckSubscriberIsDroppedNotWaitedOn(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p1")
	stream := &stuckWatchStream{ctx: t.Context(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	ended := make(chan error, 1)
	go func() { ended <- f.svc.Watch(&hostv1.WatchRequest{}, stream) }()
	<-stream.entered

	changed := make(chan struct{})
	go func() {
		defer close(changed)
		for i := range 300 {
			state := VMRunning
			if i%2 == 1 {
				state = VMStopped
			}
			f.cache.SetVMState("p1", state)
		}
	}()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("300 changes waited on a stuck subscriber")
	}

	close(stream.release)
	select {
	case err := <-ended:
		assert.Equal(t, codes.ResourceExhausted, status.Code(err), "err: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck subscriber's stream did not end")
	}
}

// A start finishes while the only watchers are a closed stream and a
// subscriber that never reads, its writes to the watched stores waiting
// on neither: the hub drops the subscriber that fell behind rather than
// wait for it.
func TestStart_CompletesWithNoWatcher(t *testing.T) {
	sf := newStartFixture(t)
	f := newWatchFixture(t)
	f.svc.reg = &StartStopRegistry{}
	f.svc.runner = sf.runner
	sf.ops.onStartVM = func() {
		f.cache.AddProject(startTestProject)
		for i := range 2 * watchSubscriberBuffer {
			state := VMRunning
			if i%2 == 1 {
				state = VMStopped
			}
			f.cache.SetVMState(startTestProject, state)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	closed, err := f.client.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	recvFullState(t, closed)
	cancel()
	_, stuck := f.hub.subscribe()
	t.Cleanup(func() { f.hub.unsubscribe(stuck) })

	stream, err := f.client.StartProject(t.Context(), sf.req)
	require.NoError(t, err)
	events := receiveAll(t, stream)
	res := events[len(events)-1].GetResult()
	assert.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Contains(t, sf.log.list(), "startVM")
	select {
	case <-stuck.dropped:
	default:
		t.Fatal("the start finished, yet the hub still holds the subscriber that never read")
	}
}

// The host ServeTestHost serves reports what its own cache and routes
// hold, not an address another test left in ironProxyState.
func TestServeTestHost_WatchHoldsOnlyItsHostsProjects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ironProxyState.put("stray", projectInfo{ProjectIP: "127.42.0.99"})
	t.Cleanup(func() { ironProxyState.del("stray") })
	cache := NewStateCache()
	cache.AddProject("mine")
	hc, _ := ServeTestHost(t, identity.Prod, cache, route.New(identity.Prod.TLD))

	stream, err := hc.Watch(t.Context(), &hostv1.WatchRequest{})
	require.NoError(t, err)
	full := recvFullState(t, stream)

	assert.Contains(t, full, "mine")
	assert.NotContains(t, full, "stray")
}

// A project's record carries its iron-proxy health as the status cache
// holds it.
func TestWatch_RecordCarriesTheProxyHealth(t *testing.T) {
	f := newWatchFixture(t)
	f.cache.AddProject("p")
	f.cache.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyMissing, NeedsSecrets: true,
		Rebind: &wire.RebindReport{State: wire.RebindFailed, Attempts: 1, LastError: "ssh rebind: no known_hosts"}})

	health := recvFullState(t, f.watch(t))["p"].GetIronProxyHealth()

	require.NotNil(t, health)
	assert.Equal(t, string(wire.ProxyMissing), health.GetStatus())
	assert.True(t, health.GetNeedsSecrets())
	require.NotNil(t, health.GetRebind())
	assert.Equal(t, string(wire.RebindFailed), health.GetRebind().GetState())
	assert.EqualValues(t, 1, health.GetRebind().GetAttempts())
	assert.Equal(t, "ssh rebind: no known_hosts", health.GetRebind().GetLastError())
}

// A project whose route set is empty still has one, with no routes.
func TestWatch_AnEmptyRouteSetIsSent(t *testing.T) {
	f := newWatchFixture(t)
	require.NoError(t, f.routes.Apply("empty", nil))

	rec := recvFullState(t, f.watch(t))["empty"]

	require.NotNil(t, rec)
	require.NotNil(t, rec.RouteSet)
	assert.Empty(t, rec.GetRouteSet().GetRoutes())
}
