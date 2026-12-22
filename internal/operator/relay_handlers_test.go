package operator

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// requireOneCall asserts the stub was sent exactly want, on method.
func requireOneCall(t *testing.T, stub *relayStub, method string, want proto.Message) {
	t.Helper()
	got := stub.requests()
	require.Len(t, got, 1, "%v", got)
	assert.Equal(t, method, got[0].method)
	assert.True(t, proto.Equal(want, got[0].req), "request: got %v, want %v", got[0].req, want)
}

// relayRoute is one relayed route: the host call it reaches, the
// request that call is sent, the stub's answer, and the client call
// that drives the route and checks that answer reached it.
type relayRoute struct {
	pattern string
	// unset, when set, names a row that leaves an optional field unset;
	// the request must reach the host with it unset too.
	unset  string
	method string
	want   proto.Message
	// resp answers a unary call; events a stream.
	resp   proto.Message
	events []proto.Message
	call   func(t *testing.T, ctx context.Context, c *client.Client, socket string)
}

// relayRoutes are every route the operator relays to the host.
func relayRoutes() []relayRoute {
	firstIP := identity.Prod.PoolIPs()[0]
	return []relayRoute{
		{
			pattern: "/status/all", method: hostv1.HostService_StatusAll_FullMethodName,
			want: &hostv1.StatusAllRequest{},
			resp: &hostv1.StatusAllResponse{Projects: []*hostv1.ProjectSummary{{Name: "p", VmRunning: true}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.StatusAll(ctx)
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "p", got[0].Name)
				assert.True(t, got[0].VMRunning)
			},
		},
		{
			pattern: "/project/start", method: hostv1.HostService_StartProject_FullMethodName,
			want:   &hostv1.StartProjectRequest{Project: "p", MacCwd: "/w", ProjectIp: firstIP},
			events: []proto.Message{&hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_FAILED, Error: proto.String("boom")}}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				res, err := c.StartProject(ctx, &hostv1.StartProjectRequest{Project: "p", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
				require.NoError(t, err)
				assert.Equal(t, "boom", res.GetError())
			},
		},
		{
			pattern: "/project/start/cancel", method: hostv1.HostService_CancelStart_FullMethodName,
			want: &hostv1.CancelStartRequest{Project: "p"}, resp: &hostv1.CancelStartResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				require.NoError(t, c.CancelStart(ctx, "p"))
			},
		},
		{
			pattern: "/project/busy", method: hostv1.HostService_ProjectsBusy_FullMethodName,
			want: &hostv1.ProjectsBusyRequest{}, resp: &hostv1.ProjectsBusyResponse{Starting: []string{"a"}, Stopping: []string{"b"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ProjectsBusy(ctx)
				require.NoError(t, err)
				assert.Equal(t, []string{"a"}, got.GetStarting())
				assert.Equal(t, []string{"b"}, got.GetStopping())
			},
		},
		{
			pattern: "/project/resolve", method: hostv1.HostService_ResolveProject_FullMethodName,
			want: &hostv1.ResolveProjectRequest{MacCwd: "/w", Project: "guest"}, resp: &hostv1.ResolveProjectResponse{Project: "real"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ResolveProject(ctx, "/w", "guest")
				require.NoError(t, err)
				assert.Equal(t, "real", got)
			},
		},
		{
			pattern: "/project/attach", method: hostv1.HostService_AttachProject_FullMethodName,
			want: &hostv1.AttachProjectRequest{Project: "p"}, resp: &hostv1.AttachProjectResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.AttachProject(ctx, "p")
				require.NoError(t, err)
				assert.Equal(t, guesthost.For("p"), got.HostAlias)
			},
		},
		{
			pattern: "/project/stop", method: hostv1.HostService_StopProject_FullMethodName,
			want:   &hostv1.StopProjectRequest{Project: "p", Destroy: true},
			events: []proto.Message{&hostv1.StopEvent{Event: &hostv1.StopEvent_Result{Result: &hostv1.StopResult{State: hostv1.StopState_STOP_STATE_SUCCEEDED, StepsDone: []string{"x"}}}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				res, err := c.StopProject(ctx, &hostv1.StopProjectRequest{Project: "p", Destroy: true}, func(*hostv1.StopEvent) {})
				require.NoError(t, err)
				assert.Equal(t, []string{"x"}, res.GetStepsDone())
			},
		},
		{
			pattern: "/project/stop/preview", method: hostv1.HostService_StopPreview_FullMethodName,
			want: &hostv1.StopPreviewRequest{Project: "p", SkipSnapshot: true}, resp: &hostv1.StopPreviewResponse{Refusal: proto.String("no")},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.StopPreview(ctx, &hostv1.StopPreviewRequest{Project: "p", SkipSnapshot: true})
				require.NoError(t, err)
				assert.Equal(t, "no", got.GetRefusal())
			},
		},
		{
			pattern: "/project/stop/cancel", method: hostv1.HostService_CancelStop_FullMethodName,
			want: &hostv1.CancelStopRequest{Project: "p"}, resp: &hostv1.CancelStopResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				require.NoError(t, c.CancelStop(ctx, "p"))
			},
		},
		{
			pattern: "/project/reconcile", method: hostv1.HostService_ReconcileProject_FullMethodName,
			want: &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: "/w", ProjectIp: firstIP},
			resp: &hostv1.ReconcileProjectResponse{Applied: []*hostv1.ReconcileChange{{Kind: "env_change", Summary: "~ env"}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ReconcileProject(ctx, &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: "/w"})
				require.NoError(t, err)
				require.Len(t, got.GetApplied(), 1)
				assert.Equal(t, "~ env", got.GetApplied()[0].GetSummary())
			},
		},
		{
			pattern: "/project/status", method: hostv1.HostService_ProjectStatus_FullMethodName,
			want: &hostv1.ProjectStatusRequest{Project: "p"}, resp: &hostv1.ProjectStatusResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ProjectStatus(ctx, &hostv1.ProjectStatusRequest{Project: "p"})
				require.NoError(t, err)
				assert.Equal(t, hostv1.SandboxState_SANDBOX_STATE_RUNNING, got.GetSandboxState())
			},
		},
		{
			// Any bytes: protojson base64s them.
			pattern: "/project/secret/set", method: hostv1.HostService_SecretSet_FullMethodName,
			want: &hostv1.SecretSetRequest{Project: "p", Name: "x", Value: []byte("a\nü\xff")}, resp: &hostv1.SecretSetResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				require.NoError(t, c.SecretSet(ctx, "p", "x", []byte("a\nü\xff")))
			},
		},
		{
			pattern: "/project/secret/get", method: hostv1.HostService_SecretGet_FullMethodName,
			want: &hostv1.SecretGetRequest{Project: "p", Name: "x"}, resp: &hostv1.SecretGetResponse{Value: []byte("a\nü\xff")},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SecretGet(ctx, "p", "x")
				require.NoError(t, err)
				assert.Equal(t, []byte("a\nü\xff"), got)
			},
		},
		{
			pattern: "/project/secret/list", method: hostv1.HostService_SecretList_FullMethodName,
			want: &hostv1.SecretListRequest{Project: "p"}, resp: &hostv1.SecretListResponse{Names: []string{"x", "y"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SecretList(ctx, "p")
				require.NoError(t, err)
				assert.Equal(t, []string{"x", "y"}, got)
			},
		},
		{
			pattern: "/project/secret/delete", method: hostv1.HostService_SecretDelete_FullMethodName,
			want: &hostv1.SecretDeleteRequest{Project: "p", Name: "x"}, resp: &hostv1.SecretDeleteResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				require.NoError(t, c.SecretDelete(ctx, "p", "x"))
			},
		},
		{
			pattern: "/project/volumes/rm", method: hostv1.HostService_VolumeRemove_FullMethodName,
			want: &hostv1.VolumeRemoveRequest{Project: "p", MacCwd: "/w", Name: "old"}, resp: &hostv1.VolumeRemoveResponse{FreedBytes: 42},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				freed, err := c.VolumeRemove(ctx, "p", "/w", "old")
				require.NoError(t, err)
				assert.Equal(t, int64(42), freed)
			},
		},
		{
			pattern: "/project/volumes", method: hostv1.HostService_VolumeList_FullMethodName,
			want: &hostv1.VolumeListRequest{Project: "p", MacCwd: "/w"},
			events: []proto.Message{
				&hostv1.VolumeListEvent{Event: &hostv1.VolumeListEvent_Waiting{Waiting: &hostv1.Waiting{Text: "p is busy"}}},
				&hostv1.VolumeListEvent{Event: &hostv1.VolumeListEvent_Result{Result: &hostv1.VolumeListResponse{Volumes: []*hostv1.Volume{{Name: "data"}}}}},
			},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				var waited []string
				got, err := c.VolumeList(ctx, "p", "/w", func(text string) { waited = append(waited, text) })
				require.NoError(t, err)
				assert.Equal(t, []string{"p is busy"}, waited)
				require.Len(t, got, 1)
				assert.Equal(t, "data", got[0].GetName())
			},
		},
		{
			pattern: "/project/validate", method: hostv1.HostService_ValidateProject_FullMethodName,
			want: &hostv1.ValidateProjectRequest{MacCwd: "/w"}, resp: &hostv1.ValidateProjectResponse{Errors: []string{"bad"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ValidateProject(ctx, "/w")
				require.NoError(t, err)
				assert.Equal(t, []string{"bad"}, got.GetErrors())
			},
		},
		{
			pattern: "/project/run", method: hostv1.HostService_RunFunction_FullMethodName,
			want: &hostv1.RunFunctionRequest{Project: "p", Function: "build", MacCwd: "/w"},
			events: []proto.Message{
				&hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Waiting{Waiting: &hostv1.Waiting{Text: "p is busy"}}},
				&hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Result{Result: &hostv1.RunFunctionResponse{Script: []byte("build")}}},
			},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				var waited []string
				got, err := c.RunFunction(ctx, &hostv1.RunFunctionRequest{Project: "p", Function: "build", MacCwd: "/w"}, func(text string) { waited = append(waited, text) })
				require.NoError(t, err)
				assert.Equal(t, []string{"p is busy"}, waited)
				assert.Equal(t, "build", string(got.GetScript()))
			},
		},
		{
			pattern: "/project/passthrough/open", method: hostv1.HostService_PassthroughOpen_FullMethodName,
			want: &hostv1.PassthroughOpenRequest{Project: "p", DurationSeconds: 60}, resp: &hostv1.PassthroughOpenResponse{ExpiresSeconds: 60},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PassthroughOpen(ctx, "p", 60)
				require.NoError(t, err)
				assert.EqualValues(t, 60, got.GetExpiresSeconds())
			},
		},
		{
			pattern: "/project/passthrough/pending", method: hostv1.HostService_PassthroughPending_FullMethodName,
			want: &hostv1.PassthroughPendingRequest{Project: "p"}, resp: &hostv1.PassthroughPendingResponse{RequestId: "id"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PassthroughPending(ctx, "p")
				require.NoError(t, err)
				assert.Equal(t, "id", got.GetRequestId())
			},
		},
		{
			pattern: "/project/passthrough/approve", method: hostv1.HostService_PassthroughApprove_FullMethodName,
			want: &hostv1.PassthroughApproveRequest{Project: "p", RequestId: "id"}, resp: &hostv1.PassthroughApproveResponse{Reason: "x"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PassthroughApprove(ctx, "p", "id")
				require.NoError(t, err)
				assert.Equal(t, "x", got.GetReason())
			},
		},
		{
			pattern: "/project/passthrough/deny", method: hostv1.HostService_PassthroughDeny_FullMethodName,
			want: &hostv1.PassthroughDenyRequest{Project: "p"}, resp: &hostv1.PassthroughDenyResponse{Reason: "y"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PassthroughDeny(ctx, "p")
				require.NoError(t, err)
				assert.Equal(t, "y", got.GetReason())
			},
		},
		{
			pattern: "/project/passthrough/close", method: hostv1.HostService_PassthroughClose_FullMethodName,
			want: &hostv1.PassthroughCloseRequest{Project: "p"}, resp: &hostv1.PassthroughCloseResponse{WasOpen: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PassthroughClose(ctx, "p")
				require.NoError(t, err)
				assert.True(t, got.GetWasOpen())
			},
		},
		{
			pattern: "/project/egress-status", method: hostv1.HostService_EgressStatus_FullMethodName,
			want: &hostv1.EgressStatusRequest{Project: "p"}, resp: &hostv1.EgressStatusResponse{Policy: "passthrough"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.EgressStatus(ctx, "p")
				require.NoError(t, err)
				assert.Equal(t, "passthrough", got.GetPolicy())
			},
		},
		{
			pattern: "/project/denials", method: hostv1.HostService_Denials_FullMethodName,
			want: &hostv1.DenialsRequest{Project: "p"}, resp: &hostv1.DenialsResponse{Denials: []*hostv1.Denial{{Host: "a.example", Count: 2}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.Denials(ctx, "p")
				require.NoError(t, err)
				require.Len(t, got.GetDenials(), 1)
				assert.Equal(t, "a.example", got.GetDenials()[0].GetHost())
			},
		},
		{
			pattern: "/project/approve/review", method: hostv1.HostService_ApproveReview_FullMethodName,
			want: &hostv1.ApproveReviewRequest{Project: "p", MacCwd: "/w"}, resp: &hostv1.ApproveReviewResponse{Diverged: true, CurrentDevmSha: "a"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.ApproveReview(ctx, "p", "/w")
				require.NoError(t, err)
				assert.True(t, got.GetDiverged())
				assert.Equal(t, "a", got.GetCurrentDevmSha())
			},
		},
		{
			pattern: "/project/approve", method: hostv1.HostService_Approve_FullMethodName,
			want: &hostv1.ApproveRequest{Project: "p", MacCwd: "/w", DevmSha: "a", MeSha: "b", ScriptSha: "c", MeScriptSha: "d", Origin: proto.String("o")},
			resp: &hostv1.ApproveResponse{},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				_, err := c.Approve(ctx, &hostv1.ApproveRequest{Project: "p", MacCwd: "/w", DevmSha: "a", MeSha: "b", ScriptSha: "c", MeScriptSha: "d", Origin: proto.String("o")})
				require.NoError(t, err)
			},
		},
		{
			pattern: "/project/propose", method: hostv1.HostService_Propose_FullMethodName,
			want: &hostv1.ProposeRequest{Project: "p", MacCwd: "/w", Branch: proto.String("main"), Reason: proto.String("r")},
			resp: &hostv1.ProposeResponse{Message: "propose: recorded"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.Propose(ctx, "p", "/w", "main", "r")
				require.NoError(t, err)
				assert.Equal(t, "propose: recorded", got)
			},
		},
		{
			pattern: "/project/vm-status", method: hostv1.HostService_VMStatus_FullMethodName,
			want: &hostv1.VMStatusRequest{Project: "p"}, resp: &hostv1.VMStatusResponse{Present: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.VMStatus(ctx, "p")
				require.NoError(t, err)
				assert.True(t, got.GetPresent())
			},
		},
		{
			pattern: "/project/snapshot/create", method: hostv1.HostService_SnapshotCreate_FullMethodName,
			want: &hostv1.SnapshotCreateRequest{Project: "p", Entry: "pg", Source: "cli"}, resp: &hostv1.SnapshotCreateResponse{Meta: &hostv1.SnapshotMeta{Ts: "t1"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotCreate(ctx, "p", "pg", "cli")
				require.NoError(t, err)
				assert.Equal(t, "t1", got.GetMeta().GetTs())
			},
		},
		{
			pattern: "/project/snapshot/restore", method: hostv1.HostService_SnapshotRestore_FullMethodName,
			want: &hostv1.SnapshotRestoreRequest{Project: "p", Entry: "pg", Ts: proto.String("t1"), Force: true}, resp: &hostv1.SnapshotRestoreResponse{Restored: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotRestore(ctx, "p", "pg", "t1", true)
				require.NoError(t, err)
				assert.True(t, got.GetRestored())
			},
		},
		{
			pattern: "/project/snapshot/list", method: hostv1.HostService_SnapshotList_FullMethodName,
			want: &hostv1.SnapshotListRequest{Project: "p"}, resp: &hostv1.SnapshotListResponse{Metas: []*hostv1.SnapshotMeta{{ArchiveName: "ghost", Orphan: true}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotList(ctx, "p", "")
				require.NoError(t, err)
				require.Len(t, got.GetMetas(), 1)
				assert.True(t, got.GetMetas()[0].GetOrphan())
			},
		},
		{
			pattern: "/project/snapshot/prune", method: hostv1.HostService_SnapshotPrune_FullMethodName,
			want: &hostv1.SnapshotPruneRequest{Project: "p", Entry: "pg", Keep: 1}, resp: &hostv1.SnapshotPruneResponse{Removed: []string{"t0"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotPrune(ctx, "p", "pg", 1)
				require.NoError(t, err)
				assert.Equal(t, []string{"t0"}, got.GetRemoved())
			},
		},
		{
			pattern: "/project/snapshot/show", method: hostv1.HostService_SnapshotShow_FullMethodName,
			want: &hostv1.SnapshotShowRequest{Project: "p", Entry: "pg"}, resp: &hostv1.SnapshotShowResponse{Meta: &hostv1.SnapshotMeta{Ts: "t1"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotShow(ctx, "p", "pg", "")
				require.NoError(t, err)
				assert.Equal(t, "t1", got.GetMeta().GetTs())
			},
		},
		{
			pattern: "/project/snapshot/clear", method: hostv1.HostService_SnapshotClear_FullMethodName,
			want: &hostv1.SnapshotClearRequest{Project: "p", Entry: "pg"}, resp: &hostv1.SnapshotClearResponse{Removed: 1},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotClear(ctx, "p", "pg")
				require.NoError(t, err)
				assert.Equal(t, int32(1), got.GetRemoved())
			},
		},
		{
			pattern: "/env/ssh-auth-sock", method: hostv1.HostService_SetSSHAuthSock_FullMethodName,
			want: &hostv1.SetSSHAuthSockRequest{Path: "/tmp/agent.sock"}, resp: &hostv1.SetSSHAuthSockResponse{},
			call: func(t *testing.T, ctx context.Context, _ *client.Client, socket string) {
				code, _ := rawAnswer(t, socket, http.MethodPost, "/env/ssh-auth-sock", []byte(`{"path":"/tmp/agent.sock"}`))
				assert.Equal(t, http.StatusOK, code)
			},
		},
		{
			pattern: "/purge/plan", method: hostv1.HostService_PurgePlan_FullMethodName,
			want: &hostv1.PurgePlanRequest{}, resp: &hostv1.PurgePlanResponse{Items: []*hostv1.PurgeItem{{Project: "orphan", Bytes: proto.Int64(5)}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.PurgePlan(ctx)
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, int64(5), got[0].GetBytes())
			},
		},
		{
			pattern: "/purge", method: hostv1.HostService_Purge_FullMethodName,
			want: &hostv1.PurgeRequest{Projects: []string{"b", "a"}}, resp: &hostv1.PurgeResponse{Purged: []string{"a", "b"}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.Purge(ctx, []string{"b", "a"})
				require.NoError(t, err)
				assert.Equal(t, []string{"a", "b"}, got)
			},
		},
		{
			pattern: "/recipes/list", method: hostv1.HostService_RecipesList_FullMethodName,
			want: &hostv1.RecipesListRequest{Category: proto.String("ai")}, resp: &hostv1.RecipesListResponse{Recipes: []*hostv1.Recipe{{Name: "tool/ai/claude"}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesList(ctx, proto.String("ai"))
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "tool/ai/claude", got[0].GetName())
			},
		},
		{
			pattern: "/recipes/search", method: hostv1.HostService_RecipesSearch_FullMethodName,
			want: &hostv1.RecipesSearchRequest{Term: "nested", Limit: proto.Int64(20)}, resp: &hostv1.RecipesSearchResponse{Recipes: []*hostv1.Recipe{{Name: "tool/ai/claude"}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesSearch(ctx, "nested", proto.Int64(20))
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "tool/ai/claude", got[0].GetName())
			},
		},
		{
			pattern: "/recipes/get", method: hostv1.HostService_RecipesGet_FullMethodName,
			want: &hostv1.RecipesGetRequest{Name: "tool/foo"}, resp: &hostv1.RecipesGetResponse{Content: "# foo body"},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesGet(ctx, "tool/foo")
				require.NoError(t, err)
				assert.Equal(t, "# foo body", got)
			},
		},
		{
			pattern: "/recipes/asset/ls", method: hostv1.HostService_RecipesAssetList_FullMethodName,
			want: &hostv1.RecipesAssetListRequest{Name: "tool/foo"}, resp: &hostv1.RecipesAssetListResponse{Assets: []*hostv1.RecipeAsset{{Path: "blob.bin", Size: 4}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesAssetList(ctx, "tool/foo")
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, "blob.bin", got[0].GetPath())
			},
		},
		{
			pattern: "/recipes/asset/get", method: hostv1.HostService_RecipesAssetGet_FullMethodName,
			want: &hostv1.RecipesAssetGetRequest{Name: "tool/foo", Path: "blob.bin"}, resp: &hostv1.RecipesAssetGetResponse{Content: []byte{0x00, 0x01, 0x02, 0xff}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesAssetGet(ctx, "tool/foo", "blob.bin")
				require.NoError(t, err)
				assert.Equal(t, []byte{0x00, 0x01, 0x02, 0xff}, got)
			},
		},
		{
			pattern: "/recipes/sync", method: hostv1.HostService_RecipesSync_FullMethodName,
			want: &hostv1.RecipesSyncRequest{}, resp: &hostv1.RecipesSyncResponse{Version: "recipes-v2.0.0", Downloaded: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				version, downloaded, err := c.RecipesSync(ctx)
				require.NoError(t, err)
				assert.Equal(t, "recipes-v2.0.0", version)
				assert.True(t, downloaded)
			},
		},
		{
			pattern: "/project/snapshot/restore", unset: "ts", method: hostv1.HostService_SnapshotRestore_FullMethodName,
			want: &hostv1.SnapshotRestoreRequest{Project: "p", Entry: "pg"}, resp: &hostv1.SnapshotRestoreResponse{Restored: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.SnapshotRestore(ctx, "p", "pg", "", false)
				require.NoError(t, err)
				assert.True(t, got.GetRestored())
			},
		},
		{
			pattern: "/recipes/list", unset: "category", method: hostv1.HostService_RecipesList_FullMethodName,
			want: &hostv1.RecipesListRequest{}, resp: &hostv1.RecipesListResponse{Recipes: []*hostv1.Recipe{{Name: "tool/foo"}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesList(ctx, nil)
				require.NoError(t, err)
				require.Len(t, got, 1)
			},
		},
		{
			pattern: "/recipes/search", unset: "limit", method: hostv1.HostService_RecipesSearch_FullMethodName,
			want: &hostv1.RecipesSearchRequest{Term: "nested"}, resp: &hostv1.RecipesSearchResponse{Recipes: []*hostv1.Recipe{{Name: "tool/ai/claude"}}},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesSearch(ctx, "nested", nil)
				require.NoError(t, err)
				require.Len(t, got, 1)
			},
		},
		{
			pattern: "/recipes/status", method: hostv1.HostService_RecipesStatus_FullMethodName,
			want: &hostv1.RecipesStatusRequest{}, resp: &hostv1.RecipesStatusResponse{CacheDir: "/c", Cached: true},
			call: func(t *testing.T, ctx context.Context, c *client.Client, _ string) {
				got, err := c.RecipesStatus(ctx)
				require.NoError(t, err)
				assert.True(t, proto.Equal(&hostv1.RecipesStatusResponse{CacheDir: "/c", Cached: true}, got), "got %v", got)
			},
		},
	}
}

// routesServedByTheOperator are the routes the operator answers without
// calling the host.
var routesServedByTheOperator = map[string]bool{"/health": true, "/handshake": true, "/routes": true, "/version": true}

// Each relayed route reaches its own host call with the request the
// client sent, and the host's answer reaches the client. Every route
// the server registers is either here or answered by the operator
// alone.
func TestRelayHandlers_EachRouteReachesItsHostCall(t *testing.T) {
	routes := relayRoutes()
	listed := map[string]bool{}
	for _, rt := range routes {
		listed[rt.pattern] = true
		name := rt.pattern
		if rt.unset != "" {
			name += " with no " + rt.unset
		}
		t.Run(name, func(t *testing.T) {
			stub := &relayStub{}
			if rt.events != nil {
				stub.answerStream(rt.method, nil, rt.events...)
			} else {
				stub.answer(rt.method, rt.resp, nil)
			}
			srv, c := serveRelayStub(t, stub)
			rt.call(t, t.Context(), c, srv.socketPath)
			requireOneCall(t, stub, rt.method, rt.want)
		})
	}
	for _, pattern := range NewServer("", wire.Build{}, nil).patterns {
		assert.True(t, listed[pattern] || routesServedByTheOperator[pattern], "%s is neither relayed here nor answered by the operator", pattern)
	}
}

// A host refusal, a not-found and an invalid argument reach the client
// as the error the user acts on, carrying the host's text verbatim,
// through every relay helper: relayUnary (secret/get, propose,
// passthrough/pending, approve), relayUnaryAs and answerUnaryAs
// (attach), answerUnary (busy, reconcile), relayHostStream and
// relayStream (volumes, run, stop, start) and the cancels' own mapping.
func TestRelayHelpers_MapHostFailures(t *testing.T) {
	type failingRoute struct {
		method string
		stream bool
		call   func(ctx context.Context, c *client.Client) error
	}
	routes := map[string]failingRoute{
		"project/secret/get": {hostv1.HostService_SecretGet_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.SecretGet(ctx, "p", "x")
			return err
		}},
		"project/attach": {hostv1.HostService_AttachProject_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.AttachProject(ctx, "p")
			return err
		}},
		"project/busy": {hostv1.HostService_ProjectsBusy_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.ProjectsBusy(ctx)
			return err
		}},
		"project/reconcile": {hostv1.HostService_ReconcileProject_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.ReconcileProject(ctx, &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: "/w"})
			return err
		}},
		"project/volumes": {hostv1.HostService_VolumeList_FullMethodName, true, func(ctx context.Context, c *client.Client) error {
			_, err := c.VolumeList(ctx, "p", "/w", func(string) {})
			return err
		}},
		"project/volumes/rm": {hostv1.HostService_VolumeRemove_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.VolumeRemove(ctx, "p", "/w", "old")
			return err
		}},
		"project/run": {hostv1.HostService_RunFunction_FullMethodName, true, func(ctx context.Context, c *client.Client) error {
			_, err := c.RunFunction(ctx, &hostv1.RunFunctionRequest{Project: "p", Function: "f", MacCwd: "/w"}, func(string) {})
			return err
		}},
		"project/stop": {hostv1.HostService_StopProject_FullMethodName, true, func(ctx context.Context, c *client.Client) error {
			_, err := c.StopProject(ctx, &hostv1.StopProjectRequest{Project: "p"}, func(*hostv1.StopEvent) {})
			return err
		}},
		"project/start": {hostv1.HostService_StartProject_FullMethodName, true, func(ctx context.Context, c *client.Client) error {
			_, err := c.StartProject(ctx, &hostv1.StartProjectRequest{Project: "p", MacCwd: "/w"}, func(*hostv1.StartEvent) {})
			return err
		}},
		"project/propose": {hostv1.HostService_Propose_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.Propose(ctx, "p", "/w", "", "")
			return err
		}},
		"project/passthrough/pending": {hostv1.HostService_PassthroughPending_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.PassthroughPending(ctx, "p")
			return err
		}},
		"project/approve": {hostv1.HostService_Approve_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			_, err := c.Approve(ctx, &hostv1.ApproveRequest{Project: "p", MacCwd: "/w", DevmSha: "a", MeSha: "b", ScriptSha: "c", MeScriptSha: "d"})
			return err
		}},
		"project/start/cancel": {hostv1.HostService_CancelStart_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			return c.CancelStart(ctx, "p")
		}},
		"project/stop/cancel": {hostv1.HostService_CancelStop_FullMethodName, false, func(ctx context.Context, c *client.Client) error {
			return c.CancelStop(ctx, "p")
		}},
	}
	failures := map[string]struct {
		code codes.Code
		text string
		as   func(error) (string, bool)
	}{
		"refusal": {codes.FailedPrecondition, multiLineRefusal, func(err error) (string, bool) {
			var e *client.HostRefusal
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Text, true
		}},
		"not found": {codes.NotFound, `no archive for entry "pg"`, func(err error) (string, bool) {
			var e *client.HostNotFound
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Text, true
		}},
		"invalid argument": {codes.InvalidArgument, `mac_cwd "w" is not an absolute path`, func(err error) (string, bool) {
			var e *client.HostInvalidArgument
			if !errors.As(err, &e) {
				return "", false
			}
			return e.Text, true
		}},
	}
	for route, rt := range routes {
		for kind, f := range failures {
			t.Run(route+"/"+kind, func(t *testing.T) {
				stub := &relayStub{}
				hostErr := status.Error(f.code, f.text)
				if rt.stream {
					stub.answerStream(rt.method, hostErr)
				} else {
					stub.answer(rt.method, nil, hostErr)
				}
				_, c := serveRelayStub(t, stub)
				err := rt.call(t.Context(), c)
				text, ok := f.as(err)
				require.True(t, ok, "%T: %v", err, err)
				assert.Equal(t, f.text, text)
				require.Len(t, stub.requests(), 1)
			})
		}
	}
}

// A host failure that is none of those is the daemon's own: answered
// 500 with the host's status as its text, and logged once, by the
// operator, naming the route and the project.
func TestRelayHandlers_OtherHostFailureIs500AndLoggedOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		method  string
		hostErr string
		call    func(ctx context.Context, c *client.Client) error
		want    string
		logged  string
	}{
		"snapshot create": {
			hostv1.HostService_SnapshotCreate_FullMethodName, "create project=demo entry=pg: snapshot: capture: hook exit 3",
			func(ctx context.Context, c *client.Client) error {
				_, err := c.SnapshotCreate(ctx, "demo", "pg", "cli")
				return err
			},
			"project/snapshot/create: status 500: rpc error: code = Internal desc = create project=demo entry=pg: snapshot: capture: hook exit 3",
			"operator: project/snapshot/create for demo: rpc error: code = Internal desc = create project=demo entry=pg: snapshot: capture: hook exit 3",
		},
		"snapshot restore": {
			hostv1.HostService_SnapshotRestore_FullMethodName, `restore project=demo entry=pg ts="2026-11-17T1000-00": snapshot: restore: hook exit 3`,
			func(ctx context.Context, c *client.Client) error {
				_, err := c.SnapshotRestore(ctx, "demo", "pg", "2026-11-17T1000-00", false)
				return err
			},
			`project/snapshot/restore: status 500: rpc error: code = Internal desc = restore project=demo entry=pg ts="2026-11-17T1000-00": snapshot: restore: hook exit 3`,
			`operator: project/snapshot/restore for demo: rpc error: code = Internal desc = restore project=demo entry=pg ts="2026-11-17T1000-00": snapshot: restore: hook exit 3`,
		},
		"vm status": {
			hostv1.HostService_VMStatus_FullMethodName, "read baseline /x/garbled.json: unexpected end of JSON input",
			func(ctx context.Context, c *client.Client) error {
				_, err := c.VMStatus(ctx, "garbled")
				return err
			},
			"project/vm-status: status 500: rpc error: code = Internal desc = read baseline /x/garbled.json: unexpected end of JSON input",
			"operator: project/vm-status for garbled: rpc error: code = Internal desc = read baseline /x/garbled.json: unexpected end of JSON input",
		},
		"purge": {
			hostv1.HostService_Purge_FullMethodName, "could not delete a: permission denied (deleted: b)",
			func(ctx context.Context, c *client.Client) error {
				_, err := c.Purge(ctx, []string{"a", "b"})
				return err
			},
			"purge: status 500: rpc error: code = Internal desc = could not delete a: permission denied (deleted: b)",
			"operator: purge for : rpc error: code = Internal desc = could not delete a: permission denied (deleted: b)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &relayStub{}
			stub.answer(tc.method, nil, status.Error(codes.Internal, tc.hostErr))
			_, c := serveRelayStub(t, stub)
			logged := captureDaemonErrors(t)

			err := tc.call(t.Context(), c)
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
			assert.Equal(t, 1, strings.Count(logged.String(), "goroutine stack:"), logged.String())
			assert.Contains(t, logged.String(), tc.logged)
		})
	}
}

// With the daemon down the client says so, as for every command.
func TestProjectStatus_DaemonDown(t *testing.T) {
	daemonDownHome(t)
	_, err := client.New(identity.Prod).ProjectStatus(context.Background(), &hostv1.ProjectStatusRequest{Project: "p"})
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}
