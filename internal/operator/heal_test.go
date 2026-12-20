package operator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// healProject is the project the heal tests reconcile.
const healProject = "healp"

// healHostChange is the change the fake host's reconcile reports
// applying.
var healHostChange = &hostv1.ReconcileChange{Kind: "env_changed", Summary: "~ env changed"}

// crossWireFixture is an operator in front of a fake host that runs
// healProject at oldIP, an address a foreign sshd squats: the host's
// reconcile reports oldIP cross-wired, with healHostChange applied, and
// leaves the project there. The pool probe finds oldIP held. records
// carries every record of the project the operator's view takes, after
// the operator has acted on it. browser is the operator's browser
// proxy, binding through binder.
type crossWireFixture struct {
	host    *fakeHost
	book    *addressBook
	client  *client.Client
	oldIP   string
	records chan *hostv1.ProjectRecord
	browser *operatorProxy
	binder  *closeHookBinder
}

func newCrossWireFixture(t *testing.T) *crossWireFixture {
	t.Helper()
	book := newTestAddressBook(t)
	oldIP, err := book.allocate(healProject)
	require.NoError(t, err)
	probeIPInUse = func(_ identity.Config, ip string) (bool, error) { return ip == oldIP, nil }

	host, hc := newFakeHost(t)
	host.fullState(&hostv1.ProjectRecord{Project: healProject, VmRunning: true, AddressBound: true})
	host.onReconcile(func(_ context.Context, req *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error) {
		return &hostv1.ReconcileProjectResponse{
			Applied:           []*hostv1.ReconcileChange{healHostChange},
			CrossWiredAddress: proto.String(req.GetProjectIp()),
			SettledRevision:   host.revision(),
		}, nil
	})
	view := runTestView(t, hc)
	keeper := newAddressKeeper(book, view, noListeners)
	records := make(chan *hostv1.ProjectRecord, 256)
	view.onRecord(func(rec *hostv1.ProjectRecord, gone bool) {
		if !gone && rec.GetProject() == healProject {
			records <- rec
		}
	})
	dir, err := os.MkdirTemp("/tmp", "sapi-heal-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	binder := newCloseHookBinder()
	browser := newTestOperatorProxy(t, view.routes(), binder)
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, browser)
	srv.hostClient = hc
	srv.view = view
	srv.addresses = keeper
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)
	return &crossWireFixture{
		host: host, book: book, client: client.NewWithSocket(filepath.Join(dir, "s.sock")),
		oldIP: oldIP, records: records, browser: browser, binder: binder,
	}
}

func (h *crossWireFixture) reconcile() (*hostv1.ReconcileProjectResponse, error) {
	return h.client.ReconcileProject(context.Background(), &hostv1.ReconcileProjectRequest{Project: healProject, MacCwd: "/w"})
}

// movesOK has the host move the project to any address it is given:
// its record shows it bound there.
func (h *crossWireFixture) movesOK() {
	h.host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		return &hostv1.SetProjectAddressResponse{SettledRevision: h.runningAndBound()}, nil
	})
}

// runningAndBound has the host publish the project running with its
// address bound, and returns the record's revision.
func (h *crossWireFixture) runningAndBound() uint64 {
	return h.host.publish(&hostv1.ProjectRecord{Project: healProject, VmRunning: true, AddressBound: true})
}

// moves are the addresses the host was asked to move the project to.
func (h *crossWireFixture) moves(t *testing.T) []string {
	t.Helper()
	var ips []string
	for _, req := range requestsTo[*hostv1.SetProjectAddressRequest](h.host, hostv1.HostService_SetProjectAddress_FullMethodName) {
		require.Equal(t, healProject, req.GetProject())
		ips = append(ips, req.GetProjectIp())
	}
	return ips
}

// waitRecord waits for a record of the project that match accepts.
func (h *crossWireFixture) waitRecord(t *testing.T, what string, match func(*hostv1.ProjectRecord) bool) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case rec := <-h.records:
			if match(rec) {
				return
			}
		case <-timeout:
			t.Fatalf("the view never took a record of %s that %s", healProject, what)
		}
	}
}

// A reconcile that finds the project's address cross-wired moves the
// project to a fresh address the squatter does not hold: the operator
// holds it, asks the host to move the project there, and reports the
// move as an applied change after the host's own.
func TestReconcile_CrossWiredSSH_HealsToFreshIP(t *testing.T) {
	h := newCrossWireFixture(t)
	h.movesOK()

	resp, err := h.reconcile()

	require.NoError(t, err)
	require.Len(t, resp.GetApplied(), 2)
	assert.True(t, proto.Equal(healHostChange, resp.GetApplied()[0]), "the host's change is reported first: %v", resp.GetApplied()[0])
	healed := resp.GetApplied()[1]
	assert.Equal(t, "ssh_endpoint_healed", healed.GetKind())
	assert.Equal(t, h.oldIP, healed.GetOld())
	newIP := healed.GetNew()
	assert.NotEqual(t, h.oldIP, newIP)
	assert.Nil(t, healed.Service)
	assert.Nil(t, healed.Key)
	assert.Equal(t, "~ ssh endpoint healed: "+h.oldIP+":22 was answered by a foreign host key, project moved to "+newIP, healed.GetSummary())
	held, ok := h.book.lookup(healProject)
	require.True(t, ok)
	assert.Equal(t, newIP, held, "the operator holds the new address")
	assert.Equal(t, []string{"ReconcileProject", "SetProjectAddress"}, h.host.calls())
	reconciles := requestsTo[*hostv1.ReconcileProjectRequest](h.host, hostv1.HostService_ReconcileProject_FullMethodName)
	require.Len(t, reconciles, 1)
	assert.Equal(t, h.oldIP, reconciles[0].GetProjectIp(), "the reconcile is given the address the book holds")
	assert.Equal(t, []string{newIP}, h.moves(t), "the host is moved to the new address")
}

// A heal moves the project's browser listeners with it: off the
// cross-wired address, onto the new one.
func TestHealCrossWired_MovesBrowserListenersToTheNewAddress(t *testing.T) {
	h := newCrossWireFixture(t)
	h.movesOK()
	require.NoError(t, h.browser.ensure(healProject, h.oldIP))

	resp, err := h.reconcile()

	require.NoError(t, err)
	newIP := resp.GetApplied()[len(resp.GetApplied())-1].GetNew()
	require.NotEqual(t, h.oldIP, newIP)
	bound, ok := h.browser.bound(healProject)
	require.True(t, ok, "the project's browser listeners are bound after the move")
	assert.Equal(t, newIP, bound)
}

// A heal closes the project's browser listeners on oldIP while the book
// still holds oldIP: the book never hands out an address the operator
// still listens on.
func TestHealCrossWired_ClosesListenersBeforeTheBookLetsTheOldAddressGo(t *testing.T) {
	h := newCrossWireFixture(t)
	h.movesOK()
	require.NoError(t, h.browser.ensure(healProject, h.oldIP))
	var mu sync.Mutex
	var heldAtClose []string
	h.binder.setOnClose(func(ip string) {
		if ip != h.oldIP {
			return
		}
		held, _ := h.book.lookup(healProject)
		mu.Lock()
		heldAtClose = append(heldAtClose, held)
		mu.Unlock()
	})

	_, err := h.reconcile()

	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, heldAtClose, "the listeners on the old address were never closed")
	for _, held := range heldAtClose {
		assert.Equal(t, h.oldIP, held, "a listener on the old address closed after the book let it go")
	}
}

// A move the host refuses leaves the host on the old address, so the
// book goes back to it: the book and the host agree, and the project is
// not left rebinding an address the host does not hold.
func TestReconcile_RefusedHealMoveKeepsTheOldAddress(t *testing.T) {
	h := newCrossWireFixture(t)
	h.host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		return nil, hostapi.WithSettledRevision(status.New(codes.FailedPrecondition, "refused for the test"), h.host.revision()).Err()
	})

	_, err := h.reconcile()

	require.Error(t, err)
	require.Len(t, h.moves(t), 1)
	require.NotEqual(t, h.oldIP, h.moves(t)[0])
	held, ok := h.book.lookup(healProject)
	require.True(t, ok)
	assert.Equal(t, h.oldIP, held)
}

// A heal whose move fails answers Internal naming the project and both
// addresses. The failed move leaves the project with no address, and
// the operator frees the new one.
func TestReconcile_HealMoveFailureIsInternal(t *testing.T) {
	h := newCrossWireFixture(t)
	h.host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		undone := h.host.publish(&hostv1.ProjectRecord{Project: healProject, VmRunning: true})
		return nil, hostapi.WithSettledRevision(status.New(codes.Internal, "verify the ssh endpoint: host key mismatch"), undone).Err()
	})
	newIP := identity.Prod.PoolIPs()[1]
	require.NotEqual(t, h.oldIP, newIP)

	_, err := h.reconcile()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
	assert.Contains(t, err.Error(), healProject)
	assert.Contains(t, err.Error(), h.oldIP)
	assert.Contains(t, err.Error(), newIP)
	assert.Equal(t, []string{newIP}, h.moves(t))
	h.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })
	_, held := h.book.lookup(healProject)
	assert.False(t, held, "the unaddressed project's new address is freed")
}

// A heal that cannot pick a new address answers Internal and leaves the
// operator holding the cross-wired address; the host is not asked to
// move.
func TestReconcile_HealAllocationFailureKeepsTheOldAddress(t *testing.T) {
	h := newCrossWireFixture(t)
	probeIPInUse = func(identity.Config, string) (bool, error) { return false, errors.New("helper down") }

	_, err := h.reconcile()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 500")
	assert.Contains(t, err.Error(), "allocate a new address")
	assert.Contains(t, err.Error(), "helper down")
	held, ok := h.book.lookup(healProject)
	require.True(t, ok, "the failed heal dropped the project's address")
	assert.Equal(t, h.oldIP, held)
	assert.Equal(t, map[string]string{healProject: h.oldIP}, testAddressBookHere(t).all())
	assert.Equal(t, []string{"ReconcileProject"}, h.host.calls(), "the host was asked more than ReconcileProject")
}

// While a heal's move runs, the project's operation is still in flight:
// a record that shows it unbound releases nothing.
func TestReconcile_HealKeepsTheNewAddressDuringTheMove(t *testing.T) {
	h := newCrossWireFixture(t)
	entered, proceed := make(chan struct{}, 1), make(chan struct{})
	h.host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		entered <- struct{}{}
		<-proceed
		return &hostv1.SetProjectAddressResponse{SettledRevision: h.runningAndBound()}, nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := h.reconcile()
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the heal never moved the project")
	}
	newIP, ok := h.book.lookup(healProject)
	require.True(t, ok)
	require.NotEqual(t, h.oldIP, newIP)

	h.host.publish(&hostv1.ProjectRecord{Project: healProject, VmRunning: true})
	h.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })
	held, ok := h.book.lookup(healProject)
	assert.True(t, ok, "an unbound record during the move released the new address")
	assert.Equal(t, newIP, held)
	h.runningAndBound()
	h.waitRecord(t, "is bound again", (*hostv1.ProjectRecord).GetAddressBound)

	close(proceed)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the reconcile never answered")
	}
	held, ok = h.book.lookup(healProject)
	require.True(t, ok)
	assert.Equal(t, newIP, held)
}
