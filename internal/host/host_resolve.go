package host

import (
	"context"
	"errors"
	"path/filepath"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
)

// ResolveProject answers which project a command run in the folder
// mac_cwd acts on, given the name the folder's devm.yaml gives
// (folderProject). A folder devm will not use for that name is refused
// (FailedPrecondition) with the folder check's own text.
func (s *hostService) ResolveProject(_ context.Context, req *hostv1.ResolveProjectRequest) (*hostv1.ResolveProjectResponse, error) {
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name, err := folderProject(s.runner.ident, req.GetProject(), req.GetMacCwd(), DaemonFolderSkip)
	var refusal folderRefusal
	if errors.As(err, &refusal) {
		return nil, status.Error(codes.FailedPrecondition, refusal.Error())
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check the folder %s: %v", req.GetMacCwd(), err)
	}
	return &hostv1.ResolveProjectResponse{Project: name}, nil
}

// checkMacCwd refuses a request's mac_cwd unless it is an absolute
// path, as the CLI finds the project folder: a relative one would
// resolve against the daemon's own working directory. Every host call
// that takes a mac_cwd checks it here first
// (TestEveryMacCwdCallRefusesARelativePath).
func checkMacCwd(macCwd string) error {
	if macCwd == "" {
		return status.Error(codes.InvalidArgument, "mac_cwd required")
	}
	if !filepath.IsAbs(macCwd) {
		return status.Errorf(codes.InvalidArgument, "mac_cwd %q is not an absolute path", macCwd)
	}
	return nil
}

// checkProjectIP refuses a start, reconcile or address move that carries
// no address: the operator allocates every project's address, and the
// host never picks its own.
func checkProjectIP(projectIP string) error {
	if projectIP == "" {
		return status.Error(codes.InvalidArgument, "project_ip required")
	}
	return nil
}
