package operator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// noListeners are listener hooks for a keeper whose test is not about
// browser listeners: they do nothing.
var noListeners = listenerHooks{bind: func(string, string) <-chan struct{} { return nil }, close: func(string) {}}

// runTestView runs a view of client's Watch until the test ends and
// waits for its first full state.
func runTestView(t *testing.T, client hostv1.HostServiceClient) *operatorView {
	t.Helper()
	view := newOperatorView(identity.Prod.TLD)
	startTestView(t, client, view)
	return view
}

// startTestView runs view on client's Watch until the test ends and
// waits for its first full state.
func startTestView(t *testing.T, client hostv1.HostServiceClient, view *operatorView) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		view.run(ctx, client)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	syncCtx, syncCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer syncCancel()
	require.NoError(t, view.waitSynced(syncCtx))
}

// viewOfHostHolding is a synced view of a host whose full state is
// recs.
func viewOfHostHolding(t *testing.T, recs ...*hostv1.ProjectRecord) *operatorView {
	t.Helper()
	host, hc := newFakeHost(t)
	host.fullState(recs...)
	return runTestView(t, hc)
}

// reconnectFixture is a view of a fake host whose Watch the test can
// end and let the operator reopen. gone carries each project the view
// drops.
type reconnectFixture struct {
	host *fakeHost
	view *operatorView
	gone chan string
}

// newReconnectFixture runs a view of a fake host whose full state is
// recs.
func newReconnectFixture(t *testing.T, recs ...*hostv1.ProjectRecord) *reconnectFixture {
	t.Helper()
	host, hc := newFakeHost(t)
	host.fullState(recs...)
	view := runTestView(t, hc)
	gone := make(chan string, 4)
	view.onRecord(func(rec *hostv1.ProjectRecord, isGone bool) {
		if isGone {
			gone <- rec.GetProject()
		}
	})
	return &reconnectFixture{host: host, view: view, gone: gone}
}

// reconnectWith ends the view's stream; the host changes while it is
// down, and the stream the view reopens opens with recs as the host's
// full state.
func (r *reconnectFixture) reconnectWith(recs ...*hostv1.ProjectRecord) {
	r.host.endWatch()
	r.host.next()
	r.host.fullState(recs...)
}

func (r *reconnectFixture) waitGone(t *testing.T, project string) {
	t.Helper()
	select {
	case p := <-r.gone:
		assert.Equal(t, project, p)
	case <-time.After(10 * time.Second):
		t.Fatalf("the view did not drop %s after it resynced", project)
	}
}

// webRecord is the host's record of project, serving hostname from
// backend.
func webRecord(project, hostname, backend string) *hostv1.ProjectRecord {
	return &hostv1.ProjectRecord{Project: project, RouteSet: &hostv1.RouteSet{Routes: []*hostv1.Route{
		{Hostname: hostname, BackendHost: proto.String(backend), BackendPort: 80, Project: project},
	}}}
}

func TestOperatorView_ReconnectGetsFullStateAndDropsVanished(t *testing.T) {
	r := newReconnectFixture(t, webRecord("p1", "web.p1.test", "127.42.0.3"), webRecord("p2", "web.p2.test", "127.42.0.4"))
	_, ok := r.view.record("p1")
	require.True(t, ok)
	_, ok = r.view.record("p2")
	require.True(t, ok)

	r.reconnectWith(webRecord("p2", "web.p2.test", "127.42.0.4"))
	r.waitGone(t, "p1")

	_, ok = r.view.record("p1")
	assert.False(t, ok)
	_, ok = r.view.record("p2")
	assert.True(t, ok)
	all := r.view.routes().AllByProject()
	assert.NotContains(t, all, "p1")
	require.Contains(t, all, "p2")
	assert.Equal(t, "web.p2.test", all["p2"][0].Hostname)
	_, owned := r.view.routes().FindOwningProject("web.p1.test")
	assert.False(t, owned)
}

// A hostname that moved from a vanished project to another while the
// stream was down stays the other project's when the vanished one is
// dropped.
func TestOperatorView_ReconnectKeepsAHostnameThatMovedToAnotherProject(t *testing.T) {
	r := newReconnectFixture(t, webRecord("a", "web.x.test", "127.42.0.3"), &hostv1.ProjectRecord{Project: "b", RouteSet: &hostv1.RouteSet{}})

	r.reconnectWith(webRecord("b", "web.x.test", "127.42.0.4"))
	r.waitGone(t, "a")

	owner, ok := r.view.routes().FindOwningProject("web.x.test")
	require.True(t, ok, "dropping a removed the hostname b now holds")
	assert.Equal(t, "b", owner)
	rt, ok := r.view.routes().Lookup("web.x.test", "b")
	require.True(t, ok)
	assert.Equal(t, "127.42.0.4", rt.BackendHost)
}

// Records of two projects can arrive in either order: b taking a
// hostname a gave up, then a's record without it. The hostname stays b's.
func TestOperatorView_ReorderedRecordsKeepAMovedHostname(t *testing.T) {
	view := newOperatorView(identity.Prod.TLD)
	wire := func(project string) *hostv1.Route {
		return &hostv1.Route{Hostname: "web.x.test", BackendHost: proto.String("127.42.0.3"), BackendPort: 80, Project: project}
	}
	view.put(&hostv1.ProjectRecord{Project: "a", RouteSet: &hostv1.RouteSet{Routes: []*hostv1.Route{wire("a")}}})

	view.put(&hostv1.ProjectRecord{Project: "b", RouteSet: &hostv1.RouteSet{Routes: []*hostv1.Route{wire("b")}}})
	view.put(&hostv1.ProjectRecord{Project: "a", RouteSet: &hostv1.RouteSet{}})

	owner, ok := view.routes().FindOwningProject("web.x.test")
	require.True(t, ok, "a's later record removed the hostname b now holds")
	assert.Equal(t, "b", owner)
	assert.Equal(t, map[string][]route.Route{
		"a": {},
		"b": {{Hostname: "web.x.test", BackendHost: "127.42.0.3", BackendPort: 80, Project: "b"}},
	}, view.routes().AllByProject())
}

// syncListenerHooks are the daemon's listener hooks over proxy, except
// that bind returns once the rebind it starts is over, so a test reads
// the outcome straight after the record that caused it.
func syncListenerHooks(proxy *operatorProxy) listenerHooks {
	return listenerHooks{
		bind: func(project, ip string) <-chan struct{} {
			done := proxy.keepBound(context.Background(), project, ip)
			if done != nil {
				<-done
			}
			return done
		},
		close: proxy.close,
	}
}

// listenerKeeper is a keeper of a fresh book whose view the test feeds
// by hand, with the browser listeners of proxy, which binds through a
// fake helper. It returns the keeper too.
func listenerKeeper(t *testing.T) (*addressBook, *operatorView, *operatorProxy, *addressKeeper) {
	t.Helper()
	book := newTestAddressBook(t)
	view := newOperatorView(identity.Prod.TLD)
	proxy := newTestOperatorProxy(t, view.routes(), newFakeBinder())
	k := newAddressKeeper(book, view, syncListenerHooks(proxy))
	return book, view, proxy, k
}

func runningRecord(project string, rev uint64) *hostv1.ProjectRecord {
	return &hostv1.ProjectRecord{Project: project, Revision: rev, VmRunning: true, AddressBound: true}
}

func TestOperatorProxy_BindsWhenViewSaysRunning(t *testing.T) {
	book, view, proxy, _ := listenerKeeper(t)
	ip, err := book.allocate("p")
	require.NoError(t, err)

	view.put(runningRecord("p", 1))

	bound, ok := proxy.bound("p")
	require.True(t, ok, "a running project with its address bound has its browser listeners")
	assert.Equal(t, ip, bound)
	st, ok := proxy.rebindStatus("p")
	require.True(t, ok)
	assert.Equal(t, wire.RebindOK, st.State)
}

// A running project whose address the host has not bound yet gets no
// listeners: the address is not up to listen on.
func TestOperatorProxy_NoBindBeforeTheAddressIsBound(t *testing.T) {
	book, view, proxy, _ := listenerKeeper(t)
	_, err := book.allocate("p")
	require.NoError(t, err)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 1, VmRunning: true})

	_, ok := proxy.bound("p")
	assert.False(t, ok)
}

// A VM that stops, out of band or by a stop, has its browser listeners
// closed while its address is still held; the address goes once the
// host unbinds it.
func TestOperatorProxy_ClosesWhenViewSaysStopped(t *testing.T) {
	book, view, proxy, _ := listenerKeeper(t)
	ip, err := book.allocate("p")
	require.NoError(t, err)
	view.put(runningRecord("p", 1))
	_, ok := proxy.bound("p")
	require.True(t, ok)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 2, AddressBound: true})

	_, ok = proxy.bound("p")
	assert.False(t, ok, "a stopped VM's browser listeners are closed")
	held, ok := book.lookup("p")
	require.True(t, ok, "the host still binds the address")
	assert.Equal(t, ip, held)
	_, ok = proxy.rebindStatus("p")
	assert.False(t, ok, "the close clears the rebind status")

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 3})

	_, ok = book.lookup("p")
	assert.False(t, ok)
}

func TestOperatorProxy_ClosesWhenProjectGone(t *testing.T) {
	book, view, proxy, _ := listenerKeeper(t)
	_, err := book.allocate("p")
	require.NoError(t, err)
	view.put(runningRecord("p", 1))
	_, ok := proxy.bound("p")
	require.True(t, ok)

	view.drop("p", 2)

	_, ok = proxy.bound("p")
	assert.False(t, ok)
	_, ok = book.lookup("p")
	assert.False(t, ok)
}

// The view's full state, after a daemon restart or a reconnect, binds
// every running project's browser listeners and closes every other
// project's.
func TestOperatorProxy_ResyncBindsEveryRunningProject(t *testing.T) {
	book, view, proxy, _ := listenerKeeper(t)
	ipA, err := book.allocate("a")
	require.NoError(t, err)
	ipB, err := book.allocate("b")
	require.NoError(t, err)
	_, err = book.allocate("c")
	require.NoError(t, err)
	require.NoError(t, proxy.ensure("c", "127.42.0.200"))

	view.take(runningRecord("a", 4), false)
	view.take(runningRecord("b", 5), false)
	view.take(&hostv1.ProjectRecord{Project: "c", Revision: 3}, false)
	view.resynced(5, map[string]bool{"a": true, "b": true, "c": true})

	for project, ip := range map[string]string{"a": ipA, "b": ipB} {
		bound, ok := proxy.bound(project)
		require.True(t, ok, "%s is bound", project)
		assert.Equal(t, ip, bound)
	}
	_, ok := proxy.bound("c")
	assert.False(t, ok, "a project the host does not report running is closed")
	assert.Equal(t, map[string]string{"a": ipA, "b": ipB}, book.all())
}

// While a start or reconcile of the project is in flight, the view
// decides nothing for its listeners: a record the host published before
// the start bound the project must not close what the start's relay
// bound.
func TestOperatorProxy_InFlightStartIsLeftToItsRelay(t *testing.T) {
	_, view, proxy, k := listenerKeeper(t)
	ip, end, err := k.begin("p")
	require.NoError(t, err)
	require.NoError(t, proxy.ensure("p", ip))

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 3, AddressBound: true})
	_, ok := proxy.bound("p")
	require.True(t, ok, "a record from before the start bound the project closed its listeners")

	settled := uint64(4)
	end(&settled)
	view.put(runningRecord("p", 4))

	bound, ok := proxy.bound("p")
	require.True(t, ok)
	assert.Equal(t, ip, bound)
}

// The operator closes its listeners before the address returns to the
// pool: the address the book hands out next is never one it still
// listens on.
func TestAddressKeeper_ClosesListenersBeforeRelease(t *testing.T) {
	book := newTestAddressBook(t)
	view := newOperatorView(identity.Prod.TLD)
	proxy := newTestOperatorProxy(t, view.routes(), newFakeBinder())
	var heldAtClose []bool
	hooks := syncListenerHooks(proxy)
	closeListeners := hooks.close
	hooks.close = func(project string) {
		_, held := book.lookup(project)
		heldAtClose = append(heldAtClose, held)
		closeListeners(project)
	}
	newAddressKeeper(book, view, hooks)
	_, err := book.allocate("p")
	require.NoError(t, err)
	view.put(runningRecord("p", 1))
	_, ok := proxy.bound("p")
	require.True(t, ok)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 2})

	_, ok = book.lookup("p")
	require.False(t, ok, "the unbound address is released")
	_, ok = proxy.bound("p")
	assert.False(t, ok)
	assert.Equal(t, []bool{true}, heldAtClose, "the listeners closed while the book still held the address")
}
