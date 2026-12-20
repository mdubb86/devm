package operator

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// fakeStartHost is a host service whose StartProject sends events, then
// returns startErr, or with holdOpen waits for its stream to end and
// closes streamEnded, or with finish set waits for finish, sends final
// and reports that send on finalSent; CancelStart records the project
// and returns cancelErr.
type fakeStartHost struct {
	hostv1.UnimplementedHostServiceServer
	events      []*hostv1.StartEvent
	startErr    error
	holdOpen    bool
	streamEnded chan struct{}
	finish      chan struct{}
	final       *hostv1.StartEvent
	finalSent   chan error
	gotStart    chan *hostv1.StartProjectRequest
	cancelErr   error
	cancelled   chan string
}

func (f *fakeStartHost) StartProject(req *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	f.gotStart <- req
	for _, ev := range f.events {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	if f.finish != nil {
		<-f.finish
		err := stream.Send(f.final)
		f.finalSent <- err
		return err
	}
	if f.holdOpen {
		<-stream.Context().Done()
		close(f.streamEnded)
		return stream.Context().Err()
	}
	return f.startErr
}

func (f *fakeStartHost) CancelStart(_ context.Context, req *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
	f.cancelled <- req.GetProject()
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	return &hostv1.CancelStartResponse{}, nil
}

// startTestServer serves a Server wired to host over the in-process
// host API and returns a client for it, and a stop that returns once
// the server's handlers have.
func startTestServer(t *testing.T, host *fakeStartHost) (*client.Client, func()) {
	t.Helper()
	cl, stop, _ := startTestServerWithBook(t, host)
	return cl, stop
}

// startTestServerWithBook is startTestServer, also returning the
// operator's address book. The host has no Watch, so the operator's
// view of it stays empty.
func startTestServerWithBook(t *testing.T, host *fakeStartHost) (*client.Client, func(), *addressBook) {
	t.Helper()
	cl, stop, book, _ := startTestServerWithBinder(t, host, newFakeBinder())
	return cl, stop, book
}

// startTestServerWithBinder is startTestServerWithBook, also returning
// the operator's browser proxy, which binds through binder.
func startTestServerWithBinder(t *testing.T, host *fakeStartHost, binder listenerBinder) (*client.Client, func(), *addressBook, *operatorProxy) {
	t.Helper()
	book := newTestAddressBook(t)
	host.gotStart = make(chan *hostv1.StartProjectRequest, 1)
	host.cancelled = make(chan string, 1)
	host.streamEnded = make(chan struct{})
	hc, closeHost, err := hostapi.Dial(host)
	require.NoError(t, err)
	dir, err := os.MkdirTemp("/tmp", "sapi-start-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	view := newOperatorView(identity.Prod.TLD)
	browser := newTestOperatorProxy(t, view.routes(), binder)
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, browser)
	srv.hostClient = hc
	srv.view = view
	srv.addresses = newAddressKeeper(book, view, noListeners)
	ln, err := srv.Listen()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	stop := srv.ServeForTest(t, ln)
	return client.NewWithSocket(filepath.Join(dir, "s.sock")), stop, book, browser
}

// The host's start is given the address the operator's book holds for
// the project.
func TestStart_PassesTheOperatorsAddress(t *testing.T) {
	host := &fakeStartHost{holdOpen: true, events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
	}}
	cl, _, book := startTestServerWithBook(t, host)
	_, err := book.allocate("other")
	require.NoError(t, err)

	ctx, cliDies := context.WithCancel(context.Background())
	defer cliDies()
	go func() {
		_, _ = cl.StartProject(ctx, &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	}()

	req := <-host.gotStart
	held, ok := book.lookup("proj")
	require.True(t, ok, "the operator allocates before the host starts")
	assert.Equal(t, "127.42.0.2", held)
	assert.Equal(t, held, req.GetProjectIp())
}

// A full pool fails the start before the host is asked to do anything,
// with the text and status the start answered before the operator
// allocated.
func TestStart_ExhaustedPoolFailsBeforeHostWork(t *testing.T) {
	host := &fakeStartHost{}
	cl, _, _ := startTestServerWithBook(t, host)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	errs := captureDaemonErrors(t)

	var got []*hostv1.StartEvent
	res, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(ev *hostv1.StartEvent) { got = append(got, ev) })
	require.NoError(t, err)

	select {
	case req := <-host.gotStart:
		t.Fatalf("the host was asked to start %s", req.GetProject())
	default:
	}
	assert.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	assert.Equal(t, "starting vm: start vm: allocate project ip: "+allSquattedExhaustion(), res.GetStage()+": "+res.GetError())
	require.Len(t, got, 1)
	assert.True(t, proto.Equal(res, got[0].GetResult()))
	assert.NotContains(t, errs.String(), "allocate project ip", "a full pool is a refusal, not a daemon failure")
}

// allSquattedExhaustion is the pool-exhaustion text when a socket
// outside daemon state holds :22 on every pool address, as it read
// before the operator allocated.
func allSquattedExhaustion() string {
	return "project IP pool exhausted (20 slots); :22 held by a socket outside daemon state: " +
		strings.Join(identity.Prod.PoolIPs(), ", ") +
		" (orphan softnet, or an sshd ListenAddress bound to these IPs — a wildcard *:22 from macOS Remote Login does NOT trigger this)" +
		"; free a slot with `devm stop <project>` or remove the blocking listener"
}

func TestStartRelaysEventsInOrder(t *testing.T) {
	result := &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}
	events := []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
		// A line far past bufio.Scanner's 64 KiB default.
		{Event: &hostv1.StartEvent_Line{Line: &hostv1.OutputLine{Text: strings.Repeat("x\"", 512*1024)}}},
		{Event: &hostv1.StartEvent_Warning{Warning: &hostv1.Warning{Text: "careful"}}},
		{Event: &hostv1.StartEvent_Result{Result: result}},
	}
	host := &fakeStartHost{events: events}
	cl, _ := startTestServer(t, host)

	sock := "/tmp/agent.sock"
	timeout := int32(90)
	var got []*hostv1.StartEvent
	res, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{
		Project: "proj", MacCwd: "/work/proj", SshAuthSock: &sock, InstallStepTimeoutSeconds: &timeout,
	}, func(ev *hostv1.StartEvent) { got = append(got, ev) })
	require.NoError(t, err)

	req := <-host.gotStart
	assert.Equal(t, "proj", req.GetProject())
	assert.Equal(t, "/work/proj", req.GetMacCwd())
	assert.Equal(t, sock, req.GetSshAuthSock())
	assert.Equal(t, timeout, req.GetInstallStepTimeoutSeconds())

	require.Len(t, got, len(events))
	for i := range events {
		assert.True(t, proto.Equal(events[i], got[i]), "event %d: got %v", i, got[i])
	}
	assert.True(t, proto.Equal(result, res), "result: got %v", res)
}

// Unset optional fields reach the host unset, not as zero values.
func TestStartRelaysUnsetOptionalsAsUnset(t *testing.T) {
	host := &fakeStartHost{events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}}},
	}}
	cl, _ := startTestServer(t, host)

	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	require.NoError(t, err)
	req := <-host.gotStart
	assert.Nil(t, req.SshAuthSock)
	assert.Nil(t, req.InstallStepTimeoutSeconds)
}

// A start the host refuses — one or a stop of the project already
// running — is a 409 whose text the client returns as the refusal.
func TestStartConflictIs409(t *testing.T) {
	for _, refusal := range []string{
		"a start is already running for proj; `devm status` shows its progress, `devm stop` cancels it",
		"a stop is running for proj; wait for it to finish, then retry",
	} {
		host := &fakeStartHost{startErr: status.Error(codes.FailedPrecondition, refusal)}
		cl, _ := startTestServer(t, host)

		_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {
			t.Error("no event on a refused start")
		})
		var got *client.HostRefusal
		require.ErrorAs(t, err, &got)
		assert.Equal(t, refusal, got.Text)
	}
}

// A start the host refuses as invalid input is a 400 carrying the
// host's reason, which the client returns as it is.
func TestStartInvalidArgumentIs400(t *testing.T) {
	host := &fakeStartHost{startErr: status.Error(codes.InvalidArgument, `mac_cwd "w" is not an absolute path`)}
	cl, _ := startTestServer(t, host)

	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "w"}, func(*hostv1.StartEvent) {
		t.Error("no event on a refused start")
	})
	var invalid *client.HostInvalidArgument
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, `mac_cwd "w" is not an absolute path`, err.Error())
}

func TestStartStreamWithoutResultIsError(t *testing.T) {
	host := &fakeStartHost{events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
	}}
	cl, _ := startTestServer(t, host)

	var got int
	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) { got++ })
	require.Error(t, err)
	// The client's own suffix is pinned in client/relay_test.go.
	assert.True(t, strings.HasPrefix(err.Error(), "project/start: status 500: the host ended the stream without its last event; "), err.Error())
	assert.Equal(t, 1, got)
}

func TestCancelRelays(t *testing.T) {
	host := &fakeStartHost{}
	cl, _ := startTestServer(t, host)

	require.NoError(t, cl.CancelStart(context.Background(), "proj"))
	assert.Equal(t, "proj", <-host.cancelled)
}

func TestCancelNotFound404(t *testing.T) {
	host := &fakeStartHost{cancelErr: status.Error(codes.NotFound, "no start is running for proj")}
	cl, _ := startTestServer(t, host)

	err := cl.CancelStart(context.Background(), "proj")
	require.Error(t, err)
	var notFound *client.HostNotFound
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "no start is running for proj", notFound.Text)
}

// A CLI that goes away mid-start ends only the relay to it: the host's
// stream stays open and no cancel reaches the host.
// TestRelease_CLIDisconnectThenFailedStartReleases proves the operator
// reads on to the result.
func TestStartClientDisconnectEndsOnlyTheRelay(t *testing.T) {
	host := &fakeStartHost{
		events: []*hostv1.StartEvent{{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}}},
		finish: make(chan struct{}),
		final: &hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{
			State: hostv1.StartState_START_STATE_SUCCEEDED,
		}}},
		finalSent: make(chan error, 1),
	}
	cl, stop := startTestServer(t, host)

	ctx, cliDies := context.WithCancel(context.Background())
	defer cliDies()
	_, err := cl.StartProject(ctx, &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) { cliDies() })
	require.ErrorIs(t, err, context.Canceled)

	close(host.finish)
	require.NoError(t, <-host.finalSent, "the host's stream ended when the CLI went away")
	stop()
	select {
	case p := <-host.cancelled:
		t.Fatalf("a CLI disconnect cancelled the start of %s", p)
	default:
	}
}

// A host failure mid-start reaches the CLI with the host's reason.
func TestStartHostFailureMidStreamCarriesItsReason(t *testing.T) {
	host := &fakeStartHost{
		events:   []*hostv1.StartEvent{{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}}},
		startErr: status.Error(codes.Internal, "the guest exploded"),
	}
	cl, _ := startTestServer(t, host)

	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the guest exploded")
}

// An event line past the client's limit fails the start loudly rather
// than ending it quietly.
func TestStartClientFailsOnAnOversizedEventLine(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-start-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(strings.Repeat("x", wire.MaxEventLine+1) + "\n"))
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	_, err = client.NewWithSocket(sock).StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {
		t.Error("no event from an oversized line")
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token too long")
}

// A started project answers in a browser as soon as the CLI reports it
// started: its browser listeners are bound, on the address the start
// was given, before the CLI reads the result.
func TestStart_BrowserListenersBoundBeforeResult(t *testing.T) {
	host := &fakeStartHost{events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
		{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}}},
	}}
	cl, _, _, browser := startTestServerWithBinder(t, host, newFakeBinder())

	type boundAt struct {
		ip string
		ok bool
	}
	var atResult *boundAt
	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(ev *hostv1.StartEvent) {
		if ev.GetResult() != nil {
			ip, ok := browser.bound("proj")
			atResult = &boundAt{ip: ip, ok: ok}
		}
	})
	require.NoError(t, err)

	require.NotNil(t, atResult, "the CLI read no result")
	req := <-host.gotStart
	require.NotEmpty(t, req.GetProjectIp())
	assert.Equal(t, boundAt{ip: req.GetProjectIp(), ok: true}, *atResult)
}

// The browser listeners are convenience, not the project's boundary: a
// bind that fails leaves the start succeeded, with the failure recorded
// as the project's rebind status.
func TestStart_BrowserBindFailureDoesNotFailTheStart(t *testing.T) {
	errs := captureDaemonErrors(t)
	host := &fakeStartHost{events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}}},
	}}
	binder := newFakeBinder()
	binder.failsLeft = 1
	binder.failErr = errors.New("helper socket refused")
	cl, _, _, browser := startTestServerWithBinder(t, host, binder)

	res, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})

	require.NoError(t, err)
	assert.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState())
	_, bound := browser.bound("proj")
	assert.False(t, bound)
	st, ok := browser.rebindStatus("proj")
	require.True(t, ok)
	assert.Equal(t, wire.RebindFailed, st.State)
	assert.Contains(t, st.LastError, "helper socket refused")
	assert.Contains(t, errs.String(), "start: proj: bind its browser listeners")
}

// A start that fails binds nothing.
func TestStart_FailedStartBindsNoBrowserListeners(t *testing.T) {
	msg := "boot failed"
	host := &fakeStartHost{events: []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_FAILED, Error: &msg}}},
	}}
	binder := newFakeBinder()
	cl, _, _, browser := startTestServerWithBinder(t, host, binder)

	_, err := cl.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "proj", MacCwd: "/w"}, func(*hostv1.StartEvent) {})

	require.NoError(t, err)
	_, bound := browser.bound("proj")
	assert.False(t, bound)
	assert.Zero(t, binder.callCount())
}
