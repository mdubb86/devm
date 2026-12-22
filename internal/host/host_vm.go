package host

import (
	"context"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
)

// proposals records the Mac's proposals of projects' config files.
type proposals struct {
	ident identity.Config
	// cache holds the folder each project started from.
	cache *StateCache
}

// vmReporter reports a project's VM.
type vmReporter interface {
	vmStatus(ctx context.Context, name string) (vmState, error)
}

var _ vmReporter = (*ProjectOps)(nil)

// Propose records, as the Mac's proposal, the project's config files
// that differ from its approval, and answers what it recorded.
func (s *hostService) Propose(ctx context.Context, req *hostv1.ProposeRequest) (*hostv1.ProposeResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	// A failure's text carries its error, and the relay logs it.
	code, text, _ := recordProposal(ctx, s.proposals.ident, s.proposals.cache, project, proposeRequest{
		Cwd:    req.GetMacCwd(),
		Branch: req.GetBranch(),
		Reason: req.GetReason(),
	})
	switch code {
	case http.StatusOK:
		return &hostv1.ProposeResponse{Message: text}, nil
	// A file devm will not read, or a devm.yaml that does not
	// validate, is the user's to fix.
	case http.StatusConflict, http.StatusBadRequest:
		return nil, status.Error(codes.FailedPrecondition, text)
	default:
		return nil, status.Error(codes.Internal, text)
	}
}

// VMStatus reports whether the project's VM exists, runs and finished
// provisioning, and while it runs its address and softnet drift.
func (s *hostService) VMStatus(ctx context.Context, req *hostv1.VMStatusRequest) (*hostv1.VMStatusResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	st, err := s.vms.vmStatus(ctx, project)
	if err != nil {
		return nil, opStatus(err)
	}
	resp := &hostv1.VMStatusResponse{
		Present:      st.Present,
		Running:      st.Running,
		Provisioned:  st.Provisioned,
		Ip:           nonEmpty(st.IP),
		SoftnetDrift: softnetDriftProto(st.SoftnetDrift),
	}
	if st.PID != 0 {
		resp.Pid = proto.Int32(int32(st.PID))
	}
	return resp, nil
}

// SetSSHAuthSock sets the Mac's SSH_AUTH_SOCK the agent bridge dials;
// empty clears it.
func (s *hostService) SetSSHAuthSock(_ context.Context, req *hostv1.SetSSHAuthSockRequest) (*hostv1.SetSSHAuthSockResponse, error) {
	s.agentSock.SetUserSSHAuthSock(req.GetPath())
	return &hostv1.SetSSHAuthSockResponse{}, nil
}
