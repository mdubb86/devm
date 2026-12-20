package operator

import (
	"context"
	"net/http"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// handleSetSSHAuthSock serves POST /env/ssh-auth-sock, which e2e tests
// call to set or clear the agent socket.
func (s *Server) handleSetSSHAuthSock(w http.ResponseWriter, r *http.Request) {
	relayUnary(w, r, "env/ssh-auth-sock",
		func() *hostv1.SetSSHAuthSockRequest { return &hostv1.SetSSHAuthSockRequest{} },
		func(ctx context.Context, req *hostv1.SetSSHAuthSockRequest) (*hostv1.SetSSHAuthSockResponse, error) {
			return s.hostClient.SetSSHAuthSock(ctx, req)
		})
}
