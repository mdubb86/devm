package operator

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// relayStub is a host whose answer to each call the test sets (answer,
// answerStream, or a function of the call through set), and which
// records every request it is sent, in order. A call with no answer set
// fails as Unimplemented; unexpected, when set, is told its method
// first.
type relayStub struct {
	hostv1.UnimplementedHostServiceServer
	unexpected func(method string)
	mu         sync.Mutex
	answers    map[string]stubAnswer
	calls      []stubCall
}

// stubAnswer is what a relayStub answers one method with: resp, or for
// a stream events, then err. call, when set, answers a unary call in
// their place, and serve a stream call, sending each event through
// send.
type stubAnswer struct {
	resp   proto.Message
	events []proto.Message
	err    error
	call   func(ctx context.Context, req proto.Message) (proto.Message, error)
	serve  func(ctx context.Context, req proto.Message, send func(proto.Message) error) error
}

// stubCall is one request a relayStub was sent, by its full gRPC method
// name (hostv1.HostService_*_FullMethodName).
type stubCall struct {
	method string
	req    proto.Message
}

// answer has the stub answer method with resp, or fail it with err.
func (s *relayStub) answer(method string, resp proto.Message, err error) {
	s.set(method, stubAnswer{resp: resp, err: err})
}

// answerStream has the stub answer the stream method with events, then
// end it with err.
func (s *relayStub) answerStream(method string, err error, events ...proto.Message) {
	s.set(method, stubAnswer{events: events, err: err})
}

// set has the stub answer method with a.
func (s *relayStub) set(method string, a stubAnswer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answers == nil {
		s.answers = map[string]stubAnswer{}
	}
	s.answers[method] = a
}

// requests are the requests the stub was sent so far.
func (s *relayStub) requests() []stubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubCall(nil), s.calls...)
}

// take records req as sent to method and returns its answer. A method
// with no answer set is reported to unexpected.
func (s *relayStub) take(method string, req proto.Message) (stubAnswer, bool) {
	s.mu.Lock()
	s.calls = append(s.calls, stubCall{method: method, req: req})
	a, ok := s.answers[method]
	unexpected := s.unexpected
	s.mu.Unlock()
	if !ok && unexpected != nil {
		unexpected(method)
	}
	return a, ok
}

// stubUnary answers a unary call to s: the method is the one the call
// arrived on, so the record names what the operator called.
func stubUnary[Resp proto.Message](ctx context.Context, s *relayStub, req proto.Message) (Resp, error) {
	var none Resp
	method, _ := grpc.Method(ctx)
	a, ok := s.take(method, req)
	if !ok {
		return none, status.Errorf(codes.Unimplemented, "relayStub: no answer set for %s", method)
	}
	answer, err := a.resp, a.err
	if a.call != nil {
		answer, err = a.call(ctx, req)
	}
	if err != nil {
		return none, err
	}
	resp, ok := answer.(Resp)
	if !ok {
		return none, status.Errorf(codes.Internal, "relayStub: %s is answered with a %T", method, answer)
	}
	return resp, nil
}

// stubStream answers a stream call to s as stubUnary does.
func stubStream[Ev any](s *relayStub, req proto.Message, stream grpc.ServerStreamingServer[Ev]) error {
	method, _ := grpc.Method(stream.Context())
	a, ok := s.take(method, req)
	if !ok {
		return status.Errorf(codes.Unimplemented, "relayStub: no answer set for %s", method)
	}
	send := func(ev proto.Message) error {
		typed, ok := any(ev).(*Ev)
		if !ok {
			return status.Errorf(codes.Internal, "relayStub: %s is answered with a %T event", method, ev)
		}
		return stream.Send(typed)
	}
	if a.serve != nil {
		return a.serve(stream.Context(), req, send)
	}
	for _, ev := range a.events {
		if err := send(ev); err != nil {
			return err
		}
	}
	return a.err
}

func (s *relayStub) StartProject(req *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	return stubStream(s, req, stream)
}

func (s *relayStub) CancelStart(ctx context.Context, req *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
	return stubUnary[*hostv1.CancelStartResponse](ctx, s, req)
}

func (s *relayStub) ProjectsBusy(ctx context.Context, req *hostv1.ProjectsBusyRequest) (*hostv1.ProjectsBusyResponse, error) {
	return stubUnary[*hostv1.ProjectsBusyResponse](ctx, s, req)
}

func (s *relayStub) ResolveProject(ctx context.Context, req *hostv1.ResolveProjectRequest) (*hostv1.ResolveProjectResponse, error) {
	return stubUnary[*hostv1.ResolveProjectResponse](ctx, s, req)
}

func (s *relayStub) AttachProject(ctx context.Context, req *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
	return stubUnary[*hostv1.AttachProjectResponse](ctx, s, req)
}

func (s *relayStub) StopPreview(ctx context.Context, req *hostv1.StopPreviewRequest) (*hostv1.StopPreviewResponse, error) {
	return stubUnary[*hostv1.StopPreviewResponse](ctx, s, req)
}

func (s *relayStub) StopProject(req *hostv1.StopProjectRequest, stream hostv1.HostService_StopProjectServer) error {
	return stubStream(s, req, stream)
}

func (s *relayStub) CancelStop(ctx context.Context, req *hostv1.CancelStopRequest) (*hostv1.CancelStopResponse, error) {
	return stubUnary[*hostv1.CancelStopResponse](ctx, s, req)
}

func (s *relayStub) ReconcileProject(ctx context.Context, req *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error) {
	return stubUnary[*hostv1.ReconcileProjectResponse](ctx, s, req)
}

func (s *relayStub) ProjectStatus(ctx context.Context, req *hostv1.ProjectStatusRequest) (*hostv1.ProjectStatusResponse, error) {
	return stubUnary[*hostv1.ProjectStatusResponse](ctx, s, req)
}

func (s *relayStub) SecretSet(ctx context.Context, req *hostv1.SecretSetRequest) (*hostv1.SecretSetResponse, error) {
	return stubUnary[*hostv1.SecretSetResponse](ctx, s, req)
}

func (s *relayStub) SecretGet(ctx context.Context, req *hostv1.SecretGetRequest) (*hostv1.SecretGetResponse, error) {
	return stubUnary[*hostv1.SecretGetResponse](ctx, s, req)
}

func (s *relayStub) SecretList(ctx context.Context, req *hostv1.SecretListRequest) (*hostv1.SecretListResponse, error) {
	return stubUnary[*hostv1.SecretListResponse](ctx, s, req)
}

func (s *relayStub) SecretDelete(ctx context.Context, req *hostv1.SecretDeleteRequest) (*hostv1.SecretDeleteResponse, error) {
	return stubUnary[*hostv1.SecretDeleteResponse](ctx, s, req)
}

func (s *relayStub) VolumeList(req *hostv1.VolumeListRequest, stream hostv1.HostService_VolumeListServer) error {
	return stubStream(s, req, stream)
}

func (s *relayStub) VolumeRemove(ctx context.Context, req *hostv1.VolumeRemoveRequest) (*hostv1.VolumeRemoveResponse, error) {
	return stubUnary[*hostv1.VolumeRemoveResponse](ctx, s, req)
}

func (s *relayStub) PurgePlan(ctx context.Context, req *hostv1.PurgePlanRequest) (*hostv1.PurgePlanResponse, error) {
	return stubUnary[*hostv1.PurgePlanResponse](ctx, s, req)
}

func (s *relayStub) Purge(ctx context.Context, req *hostv1.PurgeRequest) (*hostv1.PurgeResponse, error) {
	return stubUnary[*hostv1.PurgeResponse](ctx, s, req)
}

func (s *relayStub) RecipesList(ctx context.Context, req *hostv1.RecipesListRequest) (*hostv1.RecipesListResponse, error) {
	return stubUnary[*hostv1.RecipesListResponse](ctx, s, req)
}

func (s *relayStub) RecipesSearch(ctx context.Context, req *hostv1.RecipesSearchRequest) (*hostv1.RecipesSearchResponse, error) {
	return stubUnary[*hostv1.RecipesSearchResponse](ctx, s, req)
}

func (s *relayStub) RecipesGet(ctx context.Context, req *hostv1.RecipesGetRequest) (*hostv1.RecipesGetResponse, error) {
	return stubUnary[*hostv1.RecipesGetResponse](ctx, s, req)
}

func (s *relayStub) RecipesAssetList(ctx context.Context, req *hostv1.RecipesAssetListRequest) (*hostv1.RecipesAssetListResponse, error) {
	return stubUnary[*hostv1.RecipesAssetListResponse](ctx, s, req)
}

func (s *relayStub) RecipesAssetGet(ctx context.Context, req *hostv1.RecipesAssetGetRequest) (*hostv1.RecipesAssetGetResponse, error) {
	return stubUnary[*hostv1.RecipesAssetGetResponse](ctx, s, req)
}

func (s *relayStub) RecipesSync(ctx context.Context, req *hostv1.RecipesSyncRequest) (*hostv1.RecipesSyncResponse, error) {
	return stubUnary[*hostv1.RecipesSyncResponse](ctx, s, req)
}

func (s *relayStub) RecipesStatus(ctx context.Context, req *hostv1.RecipesStatusRequest) (*hostv1.RecipesStatusResponse, error) {
	return stubUnary[*hostv1.RecipesStatusResponse](ctx, s, req)
}

func (s *relayStub) ValidateProject(ctx context.Context, req *hostv1.ValidateProjectRequest) (*hostv1.ValidateProjectResponse, error) {
	return stubUnary[*hostv1.ValidateProjectResponse](ctx, s, req)
}

func (s *relayStub) RunFunction(req *hostv1.RunFunctionRequest, stream hostv1.HostService_RunFunctionServer) error {
	return stubStream(s, req, stream)
}

func (s *relayStub) PassthroughOpen(ctx context.Context, req *hostv1.PassthroughOpenRequest) (*hostv1.PassthroughOpenResponse, error) {
	return stubUnary[*hostv1.PassthroughOpenResponse](ctx, s, req)
}

func (s *relayStub) PassthroughPending(ctx context.Context, req *hostv1.PassthroughPendingRequest) (*hostv1.PassthroughPendingResponse, error) {
	return stubUnary[*hostv1.PassthroughPendingResponse](ctx, s, req)
}

func (s *relayStub) PassthroughApprove(ctx context.Context, req *hostv1.PassthroughApproveRequest) (*hostv1.PassthroughApproveResponse, error) {
	return stubUnary[*hostv1.PassthroughApproveResponse](ctx, s, req)
}

func (s *relayStub) PassthroughDeny(ctx context.Context, req *hostv1.PassthroughDenyRequest) (*hostv1.PassthroughDenyResponse, error) {
	return stubUnary[*hostv1.PassthroughDenyResponse](ctx, s, req)
}

func (s *relayStub) PassthroughClose(ctx context.Context, req *hostv1.PassthroughCloseRequest) (*hostv1.PassthroughCloseResponse, error) {
	return stubUnary[*hostv1.PassthroughCloseResponse](ctx, s, req)
}

func (s *relayStub) EgressStatus(ctx context.Context, req *hostv1.EgressStatusRequest) (*hostv1.EgressStatusResponse, error) {
	return stubUnary[*hostv1.EgressStatusResponse](ctx, s, req)
}

func (s *relayStub) Denials(ctx context.Context, req *hostv1.DenialsRequest) (*hostv1.DenialsResponse, error) {
	return stubUnary[*hostv1.DenialsResponse](ctx, s, req)
}

func (s *relayStub) ApproveReview(ctx context.Context, req *hostv1.ApproveReviewRequest) (*hostv1.ApproveReviewResponse, error) {
	return stubUnary[*hostv1.ApproveReviewResponse](ctx, s, req)
}

func (s *relayStub) Approve(ctx context.Context, req *hostv1.ApproveRequest) (*hostv1.ApproveResponse, error) {
	return stubUnary[*hostv1.ApproveResponse](ctx, s, req)
}

func (s *relayStub) Propose(ctx context.Context, req *hostv1.ProposeRequest) (*hostv1.ProposeResponse, error) {
	return stubUnary[*hostv1.ProposeResponse](ctx, s, req)
}

func (s *relayStub) VMStatus(ctx context.Context, req *hostv1.VMStatusRequest) (*hostv1.VMStatusResponse, error) {
	return stubUnary[*hostv1.VMStatusResponse](ctx, s, req)
}

func (s *relayStub) SetSSHAuthSock(ctx context.Context, req *hostv1.SetSSHAuthSockRequest) (*hostv1.SetSSHAuthSockResponse, error) {
	return stubUnary[*hostv1.SetSSHAuthSockResponse](ctx, s, req)
}

func (s *relayStub) SnapshotCreate(ctx context.Context, req *hostv1.SnapshotCreateRequest) (*hostv1.SnapshotCreateResponse, error) {
	return stubUnary[*hostv1.SnapshotCreateResponse](ctx, s, req)
}

func (s *relayStub) SnapshotRestore(ctx context.Context, req *hostv1.SnapshotRestoreRequest) (*hostv1.SnapshotRestoreResponse, error) {
	return stubUnary[*hostv1.SnapshotRestoreResponse](ctx, s, req)
}

func (s *relayStub) SnapshotList(ctx context.Context, req *hostv1.SnapshotListRequest) (*hostv1.SnapshotListResponse, error) {
	return stubUnary[*hostv1.SnapshotListResponse](ctx, s, req)
}

func (s *relayStub) SnapshotPrune(ctx context.Context, req *hostv1.SnapshotPruneRequest) (*hostv1.SnapshotPruneResponse, error) {
	return stubUnary[*hostv1.SnapshotPruneResponse](ctx, s, req)
}

func (s *relayStub) SnapshotShow(ctx context.Context, req *hostv1.SnapshotShowRequest) (*hostv1.SnapshotShowResponse, error) {
	return stubUnary[*hostv1.SnapshotShowResponse](ctx, s, req)
}

func (s *relayStub) SnapshotClear(ctx context.Context, req *hostv1.SnapshotClearRequest) (*hostv1.SnapshotClearResponse, error) {
	return stubUnary[*hostv1.SnapshotClearResponse](ctx, s, req)
}

func (s *relayStub) StatusAll(ctx context.Context, req *hostv1.StatusAllRequest) (*hostv1.StatusAllResponse, error) {
	return stubUnary[*hostv1.StatusAllResponse](ctx, s, req)
}

// serveRelayStub serves a Server that reaches stub, under a fresh HOME
// with every pool address free, and returns it and a client for it.
// The stub has no Watch, so the operator's view of it stays empty.
func serveRelayStub(t *testing.T, stub *relayStub) (*Server, *client.Client) {
	t.Helper()
	book := newTestAddressBook(t)
	hc, closeHost, err := hostapi.Dial(stub)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	// A unix socket path is limited to 104 bytes: t.TempDir is too long.
	dir, err := os.MkdirTemp("/tmp", "sapi-stub-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	view := newOperatorView(identity.Prod.TLD)
	browser := newTestOperatorProxy(t, view.routes(), newFakeBinder())
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, browser)
	srv.hostClient = hc
	srv.view = view
	srv.addresses = newAddressKeeper(book, view, noListeners)
	srv.sshConfig = newOperatorSSHConfig(identity.Prod, view)
	srv.listeners = newOperatorListenerCheck(view, browser, srv.addresses, identity.Prod.TLD, testCheckInterval)
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)
	return srv, client.NewWithSocket(srv.socketPath)
}

// daemonDownHome points HOME at a fresh, short directory (its socket
// path must fit) where no daemon listens.
func daemonDownHome(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-down-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
}
