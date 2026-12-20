package operator

import (
	"context"
	"net/http"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// handleStopPreview serves POST /project/stop/preview.
func (s *Server) handleStopPreview(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "project/stop/preview",
		func() *hostv1.StopPreviewRequest { return &hostv1.StopPreviewRequest{} },
		func(ctx context.Context, req *hostv1.StopPreviewRequest) (*hostv1.StopPreviewResponse, error) {
			return s.hostClient.StopPreview(ctx, req)
		})
}

// handleStop serves POST /project/stop: it runs the stop or teardown
// through the host API and relays its events to the CLI, one JSON
// StopEvent per line, the last carrying the result. The relay ends when
// the CLI goes away or the daemon stops; the stop goes on, and only
// CancelStop interrupts it.
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	relayHostStream(s, w, r, "project/stop",
		func() *hostv1.StopProjectRequest { return &hostv1.StopProjectRequest{} },
		func(ctx context.Context, req *hostv1.StopProjectRequest) (func() (*hostv1.StopEvent, error), error) {
			stream, err := s.hostClient.StopProject(ctx, req)
			if err != nil {
				return nil, err
			}
			return stream.Recv, nil
		},
		func(ev *hostv1.StopEvent) bool { return ev.GetResult() != nil },
		func(f *hostv1.RelayFailure) *hostv1.StopEvent {
			return &hostv1.StopEvent{Event: &hostv1.StopEvent_Failure{Failure: f}}
		})
}

// handleStopCancel serves POST /project/stop/cancel?project=: 204 once
// the host has asked the project's running stop to end, 404 when none
// is running.
func (s *Server) handleStopCancel(w http.ResponseWriter, r *http.Request) {
	const route = "project/stop/cancel"
	if r.Method != http.MethodPost {
		http.Error(w, route+": POST only", http.StatusMethodNotAllowed)
		return
	}
	project := r.URL.Query().Get("project")
	if project == "" {
		http.Error(w, route+": project query param required", http.StatusBadRequest)
		return
	}
	ctx := daemonlog.WithProject(r.Context(), project)
	if _, err := s.hostClient.CancelStop(ctx, &hostv1.CancelStopRequest{Project: project}); err != nil {
		writeHostError(ctx, w, route, project, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
