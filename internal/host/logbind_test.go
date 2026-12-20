package host

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/secret"
)

// bindProbe logs one record from inside each kind of handler, with the
// context the handler was given.
type bindProbe struct {
	hostv1.UnimplementedHostServiceServer
}

func (bindProbe) CancelStart(ctx context.Context, _ *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
	daemonlog.Infof(ctx, "probe: unary")
	return &hostv1.CancelStartResponse{}, nil
}

func (bindProbe) ProjectsBusy(ctx context.Context, _ *hostv1.ProjectsBusyRequest) (*hostv1.ProjectsBusyResponse, error) {
	daemonlog.Infof(ctx, "probe: no project")
	return &hostv1.ProjectsBusyResponse{}, nil
}

func (bindProbe) StartProject(_ *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	daemonlog.Infof(stream.Context(), "probe: stream")
	return nil
}

// A host request's project is on every record its handler logs, for a
// unary and a server-streaming method; a request naming no project
// carries none.
func TestDial_BindsTheRequestsProject(t *testing.T) {
	records := captureRecords(t)
	client, closeFn, err := Dial(bindProbe{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })

	_, err = client.CancelStart(t.Context(), &hostv1.CancelStartRequest{Project: "unary-p"})
	require.NoError(t, err)
	_, err = client.ProjectsBusy(t.Context(), &hostv1.ProjectsBusyRequest{})
	require.NoError(t, err)
	stream, err := client.StartProject(t.Context(), &hostv1.StartProjectRequest{Project: "stream-p"})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)

	recs := records()
	assert.Equal(t, []string{"unary-p"}, projectsOf(t, recs, "probe: unary"))
	assert.Equal(t, []string{"stream-p"}, projectsOf(t, recs, "probe: stream"))
	assert.Equal(t, []string{""}, projectsOf(t, recs, "probe: no project"))
}

// assertAllAbout fails t unless every record naming project (" <project>:")
// carries it, and at least one with fragment exists.
func assertAllAbout(t *testing.T, records func() []logstore.Record, project, fragment string) {
	t.Helper()
	recs := records()
	projectsOf(t, recs, fragment)
	for _, r := range recs {
		if strings.Contains(r.Msg, " "+project+":") {
			assert.Equal(t, project, r.Project, "record %q", r.Msg)
		}
	}
}

// A failed start's records — its steps, its rollback, a rollback step
// that failed, and its result — all carry the project, though the run
// is on its own context, not the request's.
func TestStartProject_RecordsCarryTheProject(t *testing.T) {
	records := captureRecords(t)
	f := newHostServiceFixture(t)
	f.guest.onScript = failRunUser
	f.ops.teardownFlushErr = errors.New("flush boom")

	stream, err := f.client.StartProject(t.Context(), f.req)
	require.NoError(t, err)
	receiveAll(t, stream)
	<-f.returned

	assertAllAbout(t, records, startTestProject, "start: "+startTestProject+": provisioning")
	assert.Equal(t, []string{startTestProject}, projectsOf(t, records(), "flush sessions before teardown"))
	assert.NotEmpty(t, projectsOf(t, records(), "rolling back"))
}

// A stop's records — its steps and result — carry the project.
func TestStopProject_RecordsCarryTheProject(t *testing.T) {
	records := captureRecords(t)
	f := newStopFixture(t)

	_, res := f.stop(t, &hostv1.StopProjectRequest{Project: stopTestProject, Destroy: true, SkipSnapshot: true})
	require.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState())

	assertAllAbout(t, records, stopTestProject, "stop: "+stopTestProject+": "+stopVMLabel)
	assert.NotEmpty(t, projectsOf(t, records(), "teardown succeeded"))
}

// The policy server's records — its start and a request's secret-gate
// failure — carry the one project it serves.
func TestPolicyServer_RecordsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	pa := NewPolicyAuthority()
	pa.UseSecretBackend(&listErrorBackend{Backend: secret.NewFake(), listErr: errors.New("permission denied")})
	t.Cleanup(func() { pa.StopServing("pol-bind") })
	dir, err := os.MkdirTemp("", "pol")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, pa.EnsureServing("pol-bind", filepath.Join(dir, "p.sock")))

	_, err = dialPolicy(t, filepath.Join(dir, "p.sock")).TransformRequest(t.Context(), policyReq("api.example.com", "GET", "/__DEVM_SECRET_FOO__/x"))
	require.NoError(t, err)

	recs := records()
	assert.Equal(t, []string{"pol-bind"}, projectsOf(t, recs, "policy: serving egress policy for pol-bind"))
	assert.Equal(t, []string{"pol-bind"}, projectsOf(t, recs, "policy: secret backend List(pol-bind)"))
}

// A guest API request's records carry the project the listener serves.
func TestGuestAPI_RecordsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	// A cache dir that is a file: the recipes query cannot open.
	cacheDir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(cacheDir, nil, 0o600))
	go serveGuestAPIListener(ln, identity.Prod, NewStateCache(), nil, nil, &StartStopRegistry{}, newRecipesCache(cacheDir, ""), nil, "guest-bind")

	resp, err := http.Get("http://" + ln.Addr().String() + "/recipes/list")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	assert.Equal(t, []string{"guest-bind"}, projectsOf(t, records(), "recipes/list: open query"))
}

// A pop the operator could not open is logged with the project the
// guest-API listener serves.
func TestGuestAPI_PopFailureCarriesItsProject(t *testing.T) {
	records := captureRecords(t)
	f, _ := newPopFixture(t).answering(t, proto.String("no application can open it"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go serveGuestAPIListener(ln, identity.Prod, NewStateCache(), nil, nil, &StartStopRegistry{}, nil, f.pops, "pop-bind")

	resp, err := http.Post("http://"+ln.Addr().String()+"/pop", "application/json", strings.NewReader(popBody(t, PopRequest{GuestPath: "/home/devm/notes.txt"})))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	assert.Equal(t, []string{"pop-bind"}, projectsOf(t, records(), "pop: open https://files.pop-bind.test/view/home/devm/notes.txt: no application can open it"))
}

// A guest-origin connection's records carry the listener's project.
func TestGuestOrigin_RecordsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	_, _, httpsPort, cleanup := buildHairpinPair(t, identity.Prod, "origin-bind", "body")
	defer cleanup()

	raw, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpsPort))
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.Write(minimalClientHello(t, "foo.origin-bind-other.test"))
	require.NoError(t, err)
	_ = raw.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = io.ReadFull(raw, make([]byte, 7))
	require.NoError(t, err)

	recs := records()
	assert.Equal(t, []string{"origin-bind"}, projectsOf(t, recs, "guest-origin listening on"))
	assert.Equal(t, []string{"origin-bind"}, projectsOf(t, recs, "hairpin: sni mux reject"))
}

// The ssh-jump and agent-bridge connections' records carry the
// listeners' project.
func TestSSHJump_RecordsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	cfg := identity.Prod
	_, guestCA := newTestCAs(t, cfg)
	proxy := NewProxyServer(cfg, route.New(cfg.TLD), guestCA)
	_, bridgePort, err := proxy.StartSSHJumpListeners("jump-bind", t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { proxy.StopProjectListeners("jump-bind") })

	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", bridgePort))
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = ReadAgentMessage(c)
	require.NoError(t, err)

	recs := records()
	assert.Equal(t, []string{"jump-bind"}, projectsOf(t, recs, "sshjump listening on"))
	assert.Equal(t, []string{"jump-bind"}, projectsOf(t, recs, "agent-bridge: SSH_AUTH_SOCK unresolvable project=jump-bind"))
}

// A guest-origin request the handler refuses is recorded under the
// listener's project, over plain HTTP and over the own-project TLS
// server the HTTPS mux hands a connection to.
func TestGuestOrigin_RequestRecordsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	cfg := identity.Prod
	_, httpPort, httpsPort, cleanup := buildHairpinPair(t, cfg, "req-bind", "body")
	defer cleanup()

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", httpPort), nil)
	require.NoError(t, err)
	req.Host = "plain.foreign.example"
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusMisdirectedRequest, resp.StatusCode)

	sni := "api.req-bind." + cfg.TLD
	tc, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpsPort), &tls.Config{ServerName: sni, InsecureSkipVerify: true})
	require.NoError(t, err)
	defer tc.Close()
	treq, err := http.NewRequest(http.MethodGet, "https://"+sni+"/", nil)
	require.NoError(t, err)
	treq.Host = "tls.foreign.example"
	require.NoError(t, treq.Write(tc))
	tresp, err := http.ReadResponse(bufio.NewReader(tc), treq)
	require.NoError(t, err)
	tresp.Body.Close()
	require.Equal(t, http.StatusMisdirectedRequest, tresp.StatusCode)

	recs := records()
	assert.Equal(t, []string{"req-bind"}, projectsOf(t, recs, `host mux reject host="plain.foreign.example"`))
	assert.Equal(t, []string{"req-bind"}, projectsOf(t, recs, `host mux reject host="tls.foreign.example"`))
}

// The guest-origin server's own errors carry the listener's project: a
// client that rejects the guest CA's certificate fails the handshake
// the server terminates for its own project.
func TestGuestOrigin_ServerErrorsCarryItsProject(t *testing.T) {
	records := captureRecords(t)
	cfg := identity.Prod
	_, _, httpsPort, cleanup := buildHairpinPair(t, cfg, "srv-bind", "body")
	defer cleanup()

	sni := "api.srv-bind." + cfg.TLD
	_, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpsPort), &tls.Config{ServerName: sni})
	require.Error(t, err, "the guest CA is not trusted here")

	require.Eventually(t, func() bool {
		for _, r := range records() {
			if strings.Contains(r.Msg, "route: proxy(guest-origin srv-bind): http: TLS handshake error") {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	for _, p := range projectsOf(t, records(), "http: TLS handshake error") {
		assert.Equal(t, "srv-bind", p)
	}
}

// The LAN listener is daemon-wide: its serve loop logs with no project,
// though a project's request bound it.
func TestLANListener_ServeExitCarriesNoProject(t *testing.T) {
	records := captureRecords(t)
	proxy := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), nil)
	require.NoError(t, proxy.StartLANListener(daemonlog.WithProject(context.Background(), "lan-bind"), freeTCPPort(t)))
	t.Cleanup(proxy.StopLANListener)

	// Closing the listener under the server ends Serve with an error
	// that is not ErrServerClosed.
	require.NoError(t, proxy.lanListener.Close())

	require.Eventually(t, func() bool {
		for _, r := range records() {
			if strings.Contains(r.Msg, "host: LAN listener serve exited") {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{""}, projectsOf(t, records(), "host: LAN listener serve exited"))
}

// A LAN request's records carry the project of the route it matched.
func TestLANListener_RequestRecordsCarryTheRoutesProject(t *testing.T) {
	records := captureRecords(t)
	routes := route.New(identity.Prod.TLD)
	require.NoError(t, routes.Apply("lan-route", []route.Route{
		{Hostname: "web.lan-route.test", Project: "lan-route", ExposeHost: true, BackendHost: "127.0.0.1", BackendPort: freeTCPPort(t)},
	}))
	proxy := NewProxyServer(identity.Prod, routes, nil)
	port := freeTCPPort(t)
	require.NoError(t, proxy.StartLANListener(context.Background(), port))
	t.Cleanup(proxy.StopLANListener)

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
	require.NoError(t, err)
	req.Host = "web.lan-route.test"
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)

	assert.Equal(t, []string{"lan-route"}, projectsOf(t, records(), "route: proxy: 502 backend-down host=web.lan-route.test"))
}
