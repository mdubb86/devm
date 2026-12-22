package operator

import (
	"encoding/json"
	"net/http"

	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/wire"
)

// handleHandshake serves GET /handshake. Per-project proxy health is
// served from the operator's view, its rebind outcome merged with the
// operator's own.
func (s *Server) handleHandshake(w http.ResponseWriter, r *http.Request) {
	resp := wire.HandshakeResponse{Build: s.build}
	if name := r.URL.Query().Get("name"); name != "" {
		if err := projectname.ValidProjectName(name); err == nil {
			if rec, ok := s.view.record(name); ok && rec.IronProxyHealth != nil {
				h := proxyHealthFromProto(rec.IronProxyHealth)
				h.Rebind = wire.MergeRebind(s.operatorRebind(name), h.Rebind)
				resp.Proxy = &h
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
