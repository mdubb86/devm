package operator

import (
	"context"
	"errors"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// handleReconcileProject serves POST /project/reconcile. The reconcile
// is given the project's address, allocated first; the project counts
// as having an operation in flight until the host answers, and, when
// the host reports the address cross-wired, until the move off it
// (healCrossWired) answers. The calls run on a context the CLI going
// away does not end, so the mark lasts as long as they do. A failed
// allocation answers with the text the reconcile gave when the host
// allocated during its iron-proxy respawn.
func (s *Server) handleReconcileProject(w http.ResponseWriter, r *http.Request) {
	const route = "project/reconcile"
	if r.Method != http.MethodPost {
		http.Error(w, route+": POST only", http.StatusMethodNotAllowed)
		return
	}
	req := &hostv1.ReconcileProjectRequest{}
	if !decodeProtoBody(w, r, route, req) {
		return
	}
	r = r.WithContext(daemonlog.WithProject(r.Context(), req.GetProject()))
	ip, end, err := s.addresses.begin(req.GetProject())
	var invalid *operatorBadRequest
	if errors.As(err, &invalid) {
		// Answered as the host answers an invalid name.
		writeHostError(r.Context(), w, route, req.GetProject(), status.Error(codes.InvalidArgument, invalid.Error()))
		return
	}
	if err != nil {
		// A full pool is the user's to free: a refusal, not a daemon
		// failure. The status is the one a host-side allocation failure
		// answered with.
		msg := "apply iron-proxy: allocate project ip: " + err.Error()
		daemonlog.Infof(r.Context(), "%s: %s: refused: %s", route, req.GetProject(), msg)
		http.Error(w, msg, http.StatusInternalServerError)
		return
	}
	req.ProjectIp = ip
	hostCtx, cancel := s.hostOpContext(req.GetProject())
	defer cancel()
	answerUnary(w, r.Context(), route, req, func(ctx context.Context, req *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error) {
		resp, err := s.hostClient.ReconcileProject(hostCtx, req)
		if err != nil {
			end(hostapi.SettledRevisionOf(err))
			return nil, err
		}
		settled := &resp.SettledRevision
		if old := resp.CrossWiredAddress; old != nil {
			var healed *hostv1.ReconcileChange
			healed, settled, err = s.healCrossWired(hostCtx, req.GetProject(), *old, settled)
			if err != nil {
				end(settled)
				return nil, err
			}
			resp.Applied = append(resp.Applied, healed)
		}
		end(settled)
		// answerUnary notes a failed one.
		if r.Context().Err() != nil {
			daemonlog.Infof(ctx, "%s: %s: the CLI went away; the reconcile ran to its end", route, req.GetProject())
		}
		return resp, nil
	})
}
