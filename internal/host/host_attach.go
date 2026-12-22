package host

import (
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
)

// notStartedText refuses an attach to a project that is not fully
// started: its VM is not running, never finished provisioning, or its
// devm.target is not active.
const notStartedText = "not started — run `devm start`"

// startRunningText refuses an attach while project's start runs.
func startRunningText(project string) string {
	return fmt.Sprintf("a start is running for %s; `devm status` shows it", project)
}

// attachOps is what an attach reads of a project's VM.
type attachOps interface {
	vmStatus(ctx context.Context, name string) (vmState, error)
}

var _ attachOps = (*ProjectOps)(nil)

// attacher answers whether a project can be attached to.
type attacher struct {
	ops   attachOps
	guest guestexec.GuestExec
}

// AttachProject answers whether a project can be attached to: it is
// fully started, with no start running, its VM running and provisioned
// (a start finished provisioning it, which no guest can fake) and its
// devm.target active (no restart is provisioning it right now).
// Anything short of that is refused (FailedPrecondition) and never does
// start work, which is `devm start`'s alone.
func (s *hostService) AttachProject(ctx context.Context, req *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
	project := req.GetProject()
	if err := projectname.ValidProjectName(project); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.reg.startActive(project) {
		return nil, status.Error(codes.FailedPrecondition, startRunningText(project))
	}
	a := s.attach
	vm, err := a.ops.vmStatus(ctx, project)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query vm status: %v", err)
	}
	if !vm.Running || !vm.Provisioned {
		return nil, status.Error(codes.FailedPrecondition, notStartedText)
	}
	code, err := guestexec.RunRetryTransport(ctx, a.guest, project, guestexec.Command{Argv: []string{"systemctl", "is-active", "devm.target"}})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe devm.target: %v", err)
	}
	if code != 0 {
		return nil, status.Error(codes.FailedPrecondition, notStartedText)
	}
	daemonlog.Infof(ctx, "attach: %s: ready", project)
	return &hostv1.AttachProjectResponse{SettledRevision: s.watch.revision()}, nil
}
