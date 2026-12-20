package operator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

// testCheckInterval is the interval a test's listener check is built
// with. Nothing ticks on it: a test runs the check's passes itself.
const testCheckInterval = time.Minute

func withNoOperatorListenerRetryDelay(t *testing.T) {
	t.Helper()
	orig := operatorListenerRetryDelay
	operatorListenerRetryDelay = 0
	t.Cleanup(func() { operatorListenerRetryDelay = orig })
}

type listenerCheckFixture struct {
	check  *operatorListenerCheck
	proxy  *operatorProxy
	binder *fakeBinder
	view   *operatorView
	ip     string
}

// newListenerCheckFixture is a running project p holding an address in
// the operator's book, whose browser listeners the address rule has
// bound through a fake helper.
func newListenerCheckFixture(t *testing.T) listenerCheckFixture {
	t.Helper()
	withNoOperatorListenerRetryDelay(t)
	shortenOperatorRebindBackoff(t)
	book := newTestAddressBook(t)
	view := newOperatorView(identity.Prod.TLD)
	binder := newFakeBinder()
	proxy := newTestOperatorProxy(t, view.routes(), binder)
	keeper := newAddressKeeper(book, view, syncListenerHooks(proxy))
	ip, err := book.allocate("p")
	require.NoError(t, err)
	view.put(runningRecord("p", 1))
	_, ok := proxy.bound("p")
	require.True(t, ok)
	return listenerCheckFixture{
		check:  newOperatorListenerCheck(view, proxy, keeper, identity.Prod.TLD, testCheckInterval),
		proxy:  proxy,
		binder: binder,
		view:   view,
		ip:     ip,
	}
}

func (b *fakeBinder) listener(t *testing.T, ip string, port int) net.Listener {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	ln, ok := b.byAddr[fmt.Sprintf("%s:%d", ip, port)]
	require.True(t, ok, "nothing bound for %s:%d", ip, port)
	return ln
}

func (b *fakeBinder) failWith(n int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failsLeft = n
	b.failErr = err
}

func assertListenerHealth(t *testing.T, check *operatorListenerCheck, want bool) {
	t.Helper()
	healthy, known := check.listenerHealth("p")
	assert.True(t, known, "the pass reached a verdict on p")
	assert.Equal(t, want, healthy)
}

// The probe never reaches a backend, so a guest that answers nothing
// but errors cannot make the listeners look broken or get them rebound.
func TestOperatorListenerCheck_GuestOutageLeavesListenersAlone(t *testing.T) {
	f := newListenerCheckFixture(t)
	var hits atomic.Int32
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(guest.Close)
	health := route.ReservedHealth("p", "127.0.0.1", identity.Prod.TLD)
	health.BackendPort = guest.Listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, f.view.routes().ApplyReserved("p", health))
	before := f.binder.bindCount()
	logged := captureLog(t)

	f.check.runOnce(context.Background())

	assert.Equal(t, int32(0), hits.Load(), "no probe reached a backend")
	assert.Equal(t, before, f.binder.bindCount(), "no listener is rebound")
	assertListenerHealth(t, f.check, true)
	assert.NotContains(t, logged.String(), "operator: proxy:", "the probe's requests are not logged")
}

func TestOperatorListenerCheck_DeadHTTPListenerIsRebound(t *testing.T) {
	f := newListenerCheckFixture(t)
	before := f.binder.bindCount()
	require.NoError(t, f.binder.listener(t, f.ip, 80).Close())

	f.check.runOnce(context.Background())

	assert.Equal(t, before+2, f.binder.bindCount(), ":80 and :443 are rebound")
	assertListenerHealth(t, f.check, true)
	ip, ok := f.proxy.bound("p")
	assert.True(t, ok)
	assert.Equal(t, f.ip, ip)
}

func TestOperatorListenerCheck_DeadHTTPSListenerIsRebound(t *testing.T) {
	f := newListenerCheckFixture(t)
	before := f.binder.bindCount()
	require.NoError(t, f.binder.listener(t, f.ip, 443).Close())

	f.check.runOnce(context.Background())

	assert.Equal(t, before+2, f.binder.bindCount(), ":80 and :443 are rebound")
	assertListenerHealth(t, f.check, true)
}

// A repair whose rebind fails leaves the project without listeners: it
// reads unhealthy, and a later pass binds it again once binding works.
func TestOperatorListenerCheck_FailedRepairIsRetried(t *testing.T) {
	f := newListenerCheckFixture(t)
	require.NoError(t, f.binder.listener(t, f.ip, 80).Close())
	f.binder.failWith(len(operatorRebindBackoff), errors.New("helper socket refused"))

	f.check.runOnce(context.Background())

	assertListenerHealth(t, f.check, false)
	_, ok := f.proxy.bound("p")
	require.False(t, ok)
	s, ok := f.proxy.rebindStatus("p")
	require.True(t, ok)
	require.Equal(t, wire.RebindFailed, s.State)

	before := f.binder.bindCount()
	f.check.runOnce(context.Background())

	assert.Equal(t, before+2, f.binder.bindCount())
	assertListenerHealth(t, f.check, true)
	ip, ok := f.proxy.bound("p")
	assert.True(t, ok)
	assert.Equal(t, f.ip, ip)
}

// A bind under way is not judged: its outcome is not known yet.
func TestOperatorListenerCheck_PendingBindHasNoVerdict(t *testing.T) {
	f := newListenerCheckFixture(t)
	f.check.runOnce(context.Background())
	f.proxy.close("p")
	f.proxy.recordRebind("p", wire.RebindStatus{State: wire.RebindPending})
	before := f.binder.callCount()

	f.check.runOnce(context.Background())

	_, known := f.check.listenerHealth("p")
	assert.False(t, known)
	assert.Equal(t, before, f.binder.callCount(), "the check leaves a pending bind to finish")
}

// A project that stops while its listeners are being probed is not
// brought back: the rebind is skipped once the stop has closed them.
func TestOperatorListenerCheck_ClosedProjectIsNotRebound(t *testing.T) {
	f := newListenerCheckFixture(t)
	before := f.binder.bindCount()
	f.proxy.close("p")

	done, reopened := f.proxy.reopen(context.Background(), "p", f.ip)

	assert.False(t, reopened)
	assert.Nil(t, done)
	assert.Equal(t, before, f.binder.bindCount())
	_, ok := f.proxy.bound("p")
	assert.False(t, ok)
}

// A project the host no longer reports running has no verdict.
func TestOperatorListenerCheck_StoppedProjectIsUnknown(t *testing.T) {
	f := newListenerCheckFixture(t)
	f.check.runOnce(context.Background())
	f.view.put(&hostv1.ProjectRecord{Project: "p", Revision: 2, AddressBound: true})

	f.check.runOnce(context.Background())

	_, known := f.check.listenerHealth("p")
	assert.False(t, known)
}

// The check passes on the interval it was given: a running project
// whose listeners are not bound is bound again through the address rule
// on every pass.
func TestListenerCheck_TicksOnItsInterval(t *testing.T) {
	book := newTestAddressBook(t)
	view := newOperatorView(identity.Prod.TLD)
	var binds atomic.Int32
	keeper := newAddressKeeper(book, view, listenerHooks{
		bind:  func(string, string) <-chan struct{} { binds.Add(1); return nil },
		close: func(string) {},
	})
	_, err := book.allocate("p")
	require.NoError(t, err)
	view.put(runningRecord("p", 1))
	check := newOperatorListenerCheck(view, newOperatorProxy(nil, nil, view.routes), keeper, identity.Prod.TLD, 20*time.Millisecond)
	before := binds.Load()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		check.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	assert.Eventually(t, func() bool { return binds.Load()-before >= 2 }, 5*time.Second, 5*time.Millisecond,
		"the check passes at least twice on a 20ms interval")
}
