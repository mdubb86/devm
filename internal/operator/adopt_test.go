package operator

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

// adoptProject is the project a previous daemon left running in the
// adopt tests.
const adoptProject = "adoptp"

// bookHolding is the address book of a fresh HOME, holding body.
func bookHolding(t *testing.T, body string) *addressBook {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	stubPoolFree(t)
	writeAddressesFile(t, body)
	return testAddressBookHere(t)
}

// The host's adopt is given the addresses the operator's book holds; a
// project the host addressed from them is given nothing more.
func TestAdopt_UsesTheOperatorsAddresses(t *testing.T) {
	book := bookHolding(t, `{"adoptp":"127.42.0.7"}`)
	host, hc := newFakeHost(t)
	host.onAdopt(func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
		return &hostv1.AdoptProjectsResponse{}, nil
	})
	browser := newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder())

	require.NoError(t, operatorAdopt(t.Context(), hc, book, browser))

	assert.Equal(t, []string{"AdoptProjects"}, host.calls())
	adopts := requestsTo[*hostv1.AdoptProjectsRequest](host, hostv1.HostService_AdoptProjects_FullMethodName)
	require.Len(t, adopts, 1)
	assert.Equal(t, map[string]string{adoptProject: "127.42.0.7"}, adopts[0].GetAddresses())
	assert.Equal(t, map[string]string{adoptProject: "127.42.0.7"}, book.all())
}

func TestAdopt_UnaddressedRunningProjectGetsANewAddress(t *testing.T) {
	book := newTestAddressBook(t)
	host, hc := newFakeHost(t)
	host.onAdopt(func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
		return &hostv1.AdoptProjectsResponse{Unaddressed: []string{adoptProject}}, nil
	})
	host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		return &hostv1.SetProjectAddressResponse{SettledRevision: host.next()}, nil
	})
	browser := newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder())

	require.NoError(t, operatorAdopt(t.Context(), hc, book, browser))

	ip, ok := book.lookup(adoptProject)
	require.True(t, ok, "the operator allocated the project an address")
	assert.Equal(t, []string{"AdoptProjects", "SetProjectAddress"}, host.calls())
	moves := requestsTo[*hostv1.SetProjectAddressRequest](host, hostv1.HostService_SetProjectAddress_FullMethodName)
	require.Len(t, moves, 1)
	assert.True(t, proto.Equal(&hostv1.SetProjectAddressRequest{Project: adoptProject, ProjectIp: ip}, moves[0]), "the host was moved with %v", moves[0])
	bound, ok := browser.bound(adoptProject)
	require.True(t, ok, "the project's browser listeners are bound")
	assert.Equal(t, ip, bound)

	host.fullState(&hostv1.ProjectRecord{Project: adoptProject, VmRunning: true, AddressBound: true})
	view := newOperatorView(identity.Prod.TLD)
	stop, err := runOperatorView(t.Context(), hc, newAddressKeeper(book, view, noListeners))
	require.NoError(t, err)
	t.Cleanup(stop)
	dnsIP, ok := newDaemonDNSServer(identity.Prod, book, view).lookup(adoptProject)
	require.True(t, ok)
	assert.Equal(t, ip, dnsIP, "DNS answers the new address")
	assert.Equal(t, map[string]string{adoptProject: ip}, book.all(), "the first sync keeps a bound address")
}

func TestAdopt_StaleBookEntryReleasedOnSync(t *testing.T) {
	book := bookHolding(t, `{"gone":"127.42.0.9"}`)
	host, hc := newFakeHost(t)
	host.onAdopt(func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
		return &hostv1.AdoptProjectsResponse{}, nil
	})
	browser := newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder())

	require.NoError(t, operatorAdopt(t.Context(), hc, book, browser))
	host.fullState()
	stop, err := runOperatorView(t.Context(), hc, newAddressKeeper(book, newOperatorView(identity.Prod.TLD), noListeners))
	require.NoError(t, err)
	t.Cleanup(stop)

	adopts := requestsTo[*hostv1.AdoptProjectsRequest](host, hostv1.HostService_AdoptProjects_FullMethodName)
	require.Len(t, adopts, 1)
	assert.Equal(t, map[string]string{"gone": "127.42.0.9"}, adopts[0].GetAddresses())
	_, ok := book.lookup("gone")
	assert.False(t, ok, "the first sync releases an address the host does not report bound")
}

func TestWaitForHelperReady_ReturnsQuicklyWhenHelperUp(t *testing.T) {
	dir, err := os.MkdirTemp("", "hlp-rdy")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "helper.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	start := time.Now()
	waitForHelperReady(context.Background(), sock, 2*time.Second)
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 500*time.Millisecond,
		"gate should return quickly when helper is already up; took %s", elapsed)
}

func TestWaitForHelperReady_TimesOutWhenHelperMissing(t *testing.T) {
	start := time.Now()
	waitForHelperReady(context.Background(), "/tmp/does-not-exist-devm-helper.sock", 300*time.Millisecond)
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 300*time.Millisecond,
		"gate should wait for the full timeout when helper never appears")
	assert.Less(t, elapsed, 600*time.Millisecond,
		"gate should not wait beyond the timeout")
}
