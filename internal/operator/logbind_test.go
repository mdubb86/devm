package operator

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

// A relayed unary request's project is on what its host call logs and
// on the relay's own failure record.
func TestUnaryRelay_BindsTheRequestsProject(t *testing.T) {
	records := captureRecords(t)
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayUnary(w, r, "test/route",
			func() *hostv1.CancelStartRequest { return &hostv1.CancelStartRequest{} },
			func(ctx context.Context, _ *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
				daemonlog.Infof(ctx, "probe: unary call")
				return nil, status.Error(codes.Internal, "boom")
			})
	})

	code, _ := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	require.Equal(t, http.StatusInternalServerError, code)

	recs := records()
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "probe: unary call"))
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "operator: test/route for p: "))
}

// A relayed stream's project is on what its host call logs and on the
// relay's own failure record.
func TestStreamRelay_BindsTheRequestsProject(t *testing.T) {
	records := captureRecords(t)
	s := &Server{done: make(chan struct{})}
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayHostStream(s, w, r, "test/stream",
			func() *hostv1.StartProjectRequest { return &hostv1.StartProjectRequest{} },
			func(ctx context.Context, _ *hostv1.StartProjectRequest) (func() (*hostv1.StartEvent, error), error) {
				daemonlog.Infof(ctx, "probe: stream call")
				return func() (*hostv1.StartEvent, error) { return nil, io.EOF }, nil
			},
			func(ev *hostv1.StartEvent) bool { return ev.GetResult() != nil },
			startFailure)
	})

	code, _ := rawAnswer(t, sock, http.MethodPost, "/test/stream", []byte(`{"project":"p"}`))
	require.Equal(t, http.StatusInternalServerError, code)

	recs := records()
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "probe: stream call"))
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "operator: test/stream for p: "))
}

// A start the pool cannot address is refused with the project on the
// record.
func TestStart_RefusalRecordCarriesTheProject(t *testing.T) {
	host := &fakeStartHost{}
	cl, _, _ := startTestServerWithBook(t, host)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	records := captureRecords(t)

	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	require.NoError(t, err)

	assert.Equal(t, []string{"proj"}, projectsOf(t, records(), "start: proj: refused: allocate project ip"))
}

// A cancel's failure is recorded with the project the query names.
func TestCancelStart_FailureRecordCarriesTheProject(t *testing.T) {
	host := &fakeStartHost{cancelErr: status.Error(codes.Internal, "boom")}
	cl, _ := startTestServer(t, host)
	records := captureRecords(t)

	require.Error(t, cl.CancelStart(context.Background(), "proj"))

	assert.Equal(t, []string{"proj"}, projectsOf(t, records(), "operator: project/start/cancel for proj: "))
}

// Adoption over two projects records each one's address under its own
// project.
func TestAdopt_EachProjectsRecordCarriesItsProject(t *testing.T) {
	book := newTestAddressBook(t)
	host, hc := newFakeHost(t)
	host.onAdopt(func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
		return &hostv1.AdoptProjectsResponse{Unaddressed: []string{"pa", "pb"}}, nil
	})
	host.onSetAddress(func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
		return &hostv1.SetProjectAddressResponse{SettledRevision: host.next()}, nil
	})
	browser := newTestOperatorProxy(t, route.New(identity.Prod.TLD), newFakeBinder())
	records := captureRecords(t)

	require.NoError(t, operatorAdopt(t.Context(), hc, book, browser))

	recs := records()
	assert.Equal(t, []string{"pa"}, projectsOf(t, recs, "adopt: pa: given the address"))
	assert.Equal(t, []string{"pb"}, projectsOf(t, recs, "adopt: pb: given the address"))
	assert.Equal(t, []string{"pa", "pa", "pb", "pb"}, projectsOf(t, recs, "operator: proxy: HTTP"), "each project's browser listeners")
}

// The listener check's drift over two projects records each repair
// under its own project.
func TestOperatorListenerCheck_EachDriftCarriesItsProject(t *testing.T) {
	f := newListenerCheckFixture(t)
	qIP, err := f.check.keeper.book.allocate("q")
	require.NoError(t, err)
	f.view.put(runningRecord("q", 2))
	_, ok := f.proxy.bound("q")
	require.True(t, ok)
	require.NoError(t, f.binder.listener(t, f.ip, 80).Close())
	require.NoError(t, f.binder.listener(t, qIP, 80).Close())
	records := captureRecords(t)

	f.check.runOnce(context.Background())

	recs := records()
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "drift on browser-listener for p:"))
	assert.Equal(t, []string{"q"}, projectsOf(t, recs, "drift on browser-listener for q:"))
}

// A request on a project's browser listener is recorded under that
// project, whether it is proxied or finds no route.
func TestOperatorProxy_RequestRecordsCarryTheProject(t *testing.T) {
	backPort, cleanup := startBackend(t, "p's backend")
	defer cleanup()
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("p", []route.Route{
		{Hostname: "app.p.test", BackendHost: "127.0.0.1", BackendPort: backPort, Project: "p"},
	}))
	binder := newFakeBinder()
	p := newTestOperatorProxy(t, routes, binder)
	require.NoError(t, p.ensure("p", "127.42.0.60"))
	records := captureRecords(t)

	status, _ := getVia(t, binder.addr(t, "127.42.0.60", 80), "app.p.test")
	require.Equal(t, http.StatusOK, status)
	status, _ = getVia(t, binder.addr(t, "127.42.0.60", 80), "none.p.test")
	require.Equal(t, http.StatusBadGateway, status)

	recs := records()
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "operator: proxy: p GET app.p.test/"))
	assert.Equal(t, []string{"p"}, projectsOf(t, recs, "502 no-route project=p host=none.p.test"))
}
