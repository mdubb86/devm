package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
	"github.com/mdubb86/devm/internal/wire"
)

// handleAttachProject serves POST /project/attach: once the host
// answers that the project can be attached to, it writes the project's
// ssh entry and answers where ssh finds it. The entry is written before
// the answer, so ssh run on the answer finds it.
func (s *Server) handleAttachProject(w http.ResponseWriter, r *http.Request) {
	relayUnaryAs(w, r, "project/attach",
		func() *hostv1.AttachProjectRequest { return &hostv1.AttachProjectRequest{} },
		func(ctx context.Context, req *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
			return s.hostClient.AttachProject(ctx, req)
		},
		func(req *hostv1.AttachProjectRequest, resp *hostv1.AttachProjectResponse) ([]byte, error) {
			project := req.GetProject()
			if err := s.sshConfig.attach(project, resp.GetSettledRevision()); err != nil {
				return nil, fmt.Errorf("write the ssh entry of %s: %w", project, err)
			}
			body, err := json.Marshal(wire.AttachTarget{SSHConfigPath: sshconfig.Path(s.sshConfig.ident), HostAlias: guesthost.For(project)})
			if err != nil {
				return nil, fmt.Errorf("encode the answer: %w", err)
			}
			return body, nil
		})
}
