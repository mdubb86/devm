package operator

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// handleRoutes serves GET /routes, the full route table as the
// operator's view of the host holds it.
func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.view.routes().AllByProject())
}

// handleResolveProject serves POST /project/resolve.
func (s *Server) handleResolveProject(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/resolve",
		func() *hostv1.ResolveProjectRequest { return &hostv1.ResolveProjectRequest{} },
		func(ctx context.Context, req *hostv1.ResolveProjectRequest) (*hostv1.ResolveProjectResponse, error) {
			return s.hostClient.ResolveProject(ctx, req)
		})
}

// handleProjectStatus serves POST /project/status.
func (s *Server) handleProjectStatus(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/status",
		func() *hostv1.ProjectStatusRequest { return &hostv1.ProjectStatusRequest{} },
		func(ctx context.Context, req *hostv1.ProjectStatusRequest) (*hostv1.ProjectStatusResponse, error) {
			return s.hostClient.ProjectStatus(ctx, req)
		})
}

// handleSecretSet serves POST /project/secret/set.
func (s *Server) handleSecretSet(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/secret/set",
		func() *hostv1.SecretSetRequest { return &hostv1.SecretSetRequest{} },
		func(ctx context.Context, req *hostv1.SecretSetRequest) (*hostv1.SecretSetResponse, error) {
			return s.hostClient.SecretSet(ctx, req)
		})
}

// handleSecretGet serves POST /project/secret/get.
func (s *Server) handleSecretGet(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/secret/get",
		func() *hostv1.SecretGetRequest { return &hostv1.SecretGetRequest{} },
		func(ctx context.Context, req *hostv1.SecretGetRequest) (*hostv1.SecretGetResponse, error) {
			return s.hostClient.SecretGet(ctx, req)
		})
}

// handleSecretList serves POST /project/secret/list.
func (s *Server) handleSecretList(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/secret/list",
		func() *hostv1.SecretListRequest { return &hostv1.SecretListRequest{} },
		func(ctx context.Context, req *hostv1.SecretListRequest) (*hostv1.SecretListResponse, error) {
			return s.hostClient.SecretList(ctx, req)
		})
}

// handleSecretDelete serves POST /project/secret/delete.
func (s *Server) handleSecretDelete(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/secret/delete",
		func() *hostv1.SecretDeleteRequest { return &hostv1.SecretDeleteRequest{} },
		func(ctx context.Context, req *hostv1.SecretDeleteRequest) (*hostv1.SecretDeleteResponse, error) {
			return s.hostClient.SecretDelete(ctx, req)
		})
}

// handleVolumeList serves POST /project/volumes.
func (s *Server) handleVolumeList(w http.ResponseWriter, r *http.Request) {
	relayHostStream(s, w, r, "project/volumes",
		func() *hostv1.VolumeListRequest { return &hostv1.VolumeListRequest{} },
		func(ctx context.Context, req *hostv1.VolumeListRequest) (func() (*hostv1.VolumeListEvent, error), error) {
			stream, err := s.hostClient.VolumeList(ctx, req)
			if err != nil {
				return nil, err
			}
			return stream.Recv, nil
		},
		func(ev *hostv1.VolumeListEvent) bool { return ev.GetResult() != nil },
		func(f *hostv1.RelayFailure) *hostv1.VolumeListEvent {
			return &hostv1.VolumeListEvent{Event: &hostv1.VolumeListEvent_Failure{Failure: f}}
		})
}

// handleVolumeRemove serves POST /project/volumes/rm.
func (s *Server) handleVolumeRemove(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/volumes/rm",
		func() *hostv1.VolumeRemoveRequest { return &hostv1.VolumeRemoveRequest{} },
		func(ctx context.Context, req *hostv1.VolumeRemoveRequest) (*hostv1.VolumeRemoveResponse, error) {
			return s.hostClient.VolumeRemove(ctx, req)
		})
}

// handleValidateProject serves POST /project/validate.
func (s *Server) handleValidateProject(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/validate",
		func() *hostv1.ValidateProjectRequest { return &hostv1.ValidateProjectRequest{} },
		func(ctx context.Context, req *hostv1.ValidateProjectRequest) (*hostv1.ValidateProjectResponse, error) {
			return s.hostClient.ValidateProject(ctx, req)
		})
}

// handleRunFunction serves POST /project/run.
func (s *Server) handleRunFunction(w http.ResponseWriter, r *http.Request) {
	relayHostStream(s, w, r, "project/run",
		func() *hostv1.RunFunctionRequest { return &hostv1.RunFunctionRequest{} },
		func(ctx context.Context, req *hostv1.RunFunctionRequest) (func() (*hostv1.RunFunctionEvent, error), error) {
			stream, err := s.hostClient.RunFunction(ctx, req)
			if err != nil {
				return nil, err
			}
			return stream.Recv, nil
		},
		func(ev *hostv1.RunFunctionEvent) bool { return ev.GetResult() != nil },
		func(f *hostv1.RelayFailure) *hostv1.RunFunctionEvent {
			return &hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Failure{Failure: f}}
		})
}

// handlePassthroughOpen serves POST /project/passthrough/open.
func (s *Server) handlePassthroughOpen(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/passthrough/open",
		func() *hostv1.PassthroughOpenRequest { return &hostv1.PassthroughOpenRequest{} },
		func(ctx context.Context, req *hostv1.PassthroughOpenRequest) (*hostv1.PassthroughOpenResponse, error) {
			return s.hostClient.PassthroughOpen(ctx, req)
		})
}

// handlePassthroughPending serves POST /project/passthrough/pending.
func (s *Server) handlePassthroughPending(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/passthrough/pending",
		func() *hostv1.PassthroughPendingRequest { return &hostv1.PassthroughPendingRequest{} },
		func(ctx context.Context, req *hostv1.PassthroughPendingRequest) (*hostv1.PassthroughPendingResponse, error) {
			return s.hostClient.PassthroughPending(ctx, req)
		})
}

// handlePassthroughApprove serves POST /project/passthrough/approve.
func (s *Server) handlePassthroughApprove(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/passthrough/approve",
		func() *hostv1.PassthroughApproveRequest { return &hostv1.PassthroughApproveRequest{} },
		func(ctx context.Context, req *hostv1.PassthroughApproveRequest) (*hostv1.PassthroughApproveResponse, error) {
			return s.hostClient.PassthroughApprove(ctx, req)
		})
}

// handlePassthroughDeny serves POST /project/passthrough/deny.
func (s *Server) handlePassthroughDeny(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/passthrough/deny",
		func() *hostv1.PassthroughDenyRequest { return &hostv1.PassthroughDenyRequest{} },
		func(ctx context.Context, req *hostv1.PassthroughDenyRequest) (*hostv1.PassthroughDenyResponse, error) {
			return s.hostClient.PassthroughDeny(ctx, req)
		})
}

// handlePassthroughClose serves POST /project/passthrough/close.
func (s *Server) handlePassthroughClose(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/passthrough/close",
		func() *hostv1.PassthroughCloseRequest { return &hostv1.PassthroughCloseRequest{} },
		func(ctx context.Context, req *hostv1.PassthroughCloseRequest) (*hostv1.PassthroughCloseResponse, error) {
			return s.hostClient.PassthroughClose(ctx, req)
		})
}

// handleEgressStatus serves POST /project/egress-status.
func (s *Server) handleEgressStatus(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/egress-status",
		func() *hostv1.EgressStatusRequest { return &hostv1.EgressStatusRequest{} },
		func(ctx context.Context, req *hostv1.EgressStatusRequest) (*hostv1.EgressStatusResponse, error) {
			return s.hostClient.EgressStatus(ctx, req)
		})
}

// handleDenials serves POST /project/denials.
func (s *Server) handleDenials(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/denials",
		func() *hostv1.DenialsRequest { return &hostv1.DenialsRequest{} },
		func(ctx context.Context, req *hostv1.DenialsRequest) (*hostv1.DenialsResponse, error) {
			return s.hostClient.Denials(ctx, req)
		})
}

// handleApproveReview serves POST /project/approve/review.
func (s *Server) handleApproveReview(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/approve/review",
		func() *hostv1.ApproveReviewRequest { return &hostv1.ApproveReviewRequest{} },
		func(ctx context.Context, req *hostv1.ApproveReviewRequest) (*hostv1.ApproveReviewResponse, error) {
			return s.hostClient.ApproveReview(ctx, req)
		})
}

// handleApprove serves POST /project/approve.
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/approve",
		func() *hostv1.ApproveRequest { return &hostv1.ApproveRequest{} },
		func(ctx context.Context, req *hostv1.ApproveRequest) (*hostv1.ApproveResponse, error) {
			return s.hostClient.Approve(ctx, req)
		})
}

// handlePropose serves POST /project/propose.
func (s *Server) handlePropose(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/propose",
		func() *hostv1.ProposeRequest { return &hostv1.ProposeRequest{} },
		func(ctx context.Context, req *hostv1.ProposeRequest) (*hostv1.ProposeResponse, error) {
			return s.hostClient.Propose(ctx, req)
		})
}

// handleVMStatus serves POST /project/vm-status.
func (s *Server) handleVMStatus(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/vm-status",
		func() *hostv1.VMStatusRequest { return &hostv1.VMStatusRequest{} },
		func(ctx context.Context, req *hostv1.VMStatusRequest) (*hostv1.VMStatusResponse, error) {
			return s.hostClient.VMStatus(ctx, req)
		})
}

// handleSnapshotCreate serves POST /project/snapshot/create.
func (s *Server) handleSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/create",
		func() *hostv1.SnapshotCreateRequest { return &hostv1.SnapshotCreateRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotCreateRequest) (*hostv1.SnapshotCreateResponse, error) {
			return s.hostClient.SnapshotCreate(ctx, req)
		})
}

// handleSnapshotRestore serves POST /project/snapshot/restore.
func (s *Server) handleSnapshotRestore(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/restore",
		func() *hostv1.SnapshotRestoreRequest { return &hostv1.SnapshotRestoreRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotRestoreRequest) (*hostv1.SnapshotRestoreResponse, error) {
			return s.hostClient.SnapshotRestore(ctx, req)
		})
}

// handleSnapshotList serves POST /project/snapshot/list.
func (s *Server) handleSnapshotList(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/list",
		func() *hostv1.SnapshotListRequest { return &hostv1.SnapshotListRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotListRequest) (*hostv1.SnapshotListResponse, error) {
			return s.hostClient.SnapshotList(ctx, req)
		})
}

// handleSnapshotPrune serves POST /project/snapshot/prune.
func (s *Server) handleSnapshotPrune(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/prune",
		func() *hostv1.SnapshotPruneRequest { return &hostv1.SnapshotPruneRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotPruneRequest) (*hostv1.SnapshotPruneResponse, error) {
			return s.hostClient.SnapshotPrune(ctx, req)
		})
}

// handleSnapshotShow serves POST /project/snapshot/show.
func (s *Server) handleSnapshotShow(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/show",
		func() *hostv1.SnapshotShowRequest { return &hostv1.SnapshotShowRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotShowRequest) (*hostv1.SnapshotShowResponse, error) {
			return s.hostClient.SnapshotShow(ctx, req)
		})
}

// handleSnapshotClear serves POST /project/snapshot/clear.
func (s *Server) handleSnapshotClear(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/snapshot/clear",
		func() *hostv1.SnapshotClearRequest { return &hostv1.SnapshotClearRequest{} },
		func(ctx context.Context, req *hostv1.SnapshotClearRequest) (*hostv1.SnapshotClearResponse, error) {
			return s.hostClient.SnapshotClear(ctx, req)
		})
}

// handlePurgePlan serves POST /purge/plan.
func (s *Server) handlePurgePlan(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "purge/plan",
		func() *hostv1.PurgePlanRequest { return &hostv1.PurgePlanRequest{} },
		func(ctx context.Context, req *hostv1.PurgePlanRequest) (*hostv1.PurgePlanResponse, error) {
			return s.hostClient.PurgePlan(ctx, req)
		})
}

// handlePurge serves POST /purge.
func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "purge",
		func() *hostv1.PurgeRequest { return &hostv1.PurgeRequest{} },
		func(ctx context.Context, req *hostv1.PurgeRequest) (*hostv1.PurgeResponse, error) {
			return s.hostClient.Purge(ctx, req)
		})
}

func (s *Server) handleRecipesList(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/list",
		func() *hostv1.RecipesListRequest { return &hostv1.RecipesListRequest{} },
		func(ctx context.Context, req *hostv1.RecipesListRequest) (*hostv1.RecipesListResponse, error) {
			return s.hostClient.RecipesList(ctx, req)
		})
}

func (s *Server) handleRecipesSearch(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/search",
		func() *hostv1.RecipesSearchRequest { return &hostv1.RecipesSearchRequest{} },
		func(ctx context.Context, req *hostv1.RecipesSearchRequest) (*hostv1.RecipesSearchResponse, error) {
			return s.hostClient.RecipesSearch(ctx, req)
		})
}

func (s *Server) handleRecipesGet(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/get",
		func() *hostv1.RecipesGetRequest { return &hostv1.RecipesGetRequest{} },
		func(ctx context.Context, req *hostv1.RecipesGetRequest) (*hostv1.RecipesGetResponse, error) {
			return s.hostClient.RecipesGet(ctx, req)
		})
}

func (s *Server) handleRecipesAssetList(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/asset/ls",
		func() *hostv1.RecipesAssetListRequest { return &hostv1.RecipesAssetListRequest{} },
		func(ctx context.Context, req *hostv1.RecipesAssetListRequest) (*hostv1.RecipesAssetListResponse, error) {
			return s.hostClient.RecipesAssetList(ctx, req)
		})
}

func (s *Server) handleRecipesAssetGet(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/asset/get",
		func() *hostv1.RecipesAssetGetRequest { return &hostv1.RecipesAssetGetRequest{} },
		func(ctx context.Context, req *hostv1.RecipesAssetGetRequest) (*hostv1.RecipesAssetGetResponse, error) {
			return s.hostClient.RecipesAssetGet(ctx, req)
		})
}

func (s *Server) handleRecipesSync(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/sync",
		func() *hostv1.RecipesSyncRequest { return &hostv1.RecipesSyncRequest{} },
		func(ctx context.Context, req *hostv1.RecipesSyncRequest) (*hostv1.RecipesSyncResponse, error) {
			return s.hostClient.RecipesSync(ctx, req)
		})
}

func (s *Server) handleRecipesStatus(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "recipes/status",
		func() *hostv1.RecipesStatusRequest { return &hostv1.RecipesStatusRequest{} },
		func(ctx context.Context, req *hostv1.RecipesStatusRequest) (*hostv1.RecipesStatusResponse, error) {
			return s.hostClient.RecipesStatus(ctx, req)
		})
}
