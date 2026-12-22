package host

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/scriptfile"
)

// projectConfigs reads projects' devm.yaml for the CLI, which reads
// only project.name itself.
type projectConfigs struct {
	ident identity.Config
	locks *ProjectLocks
}

// ValidateProject validates the working copy of the config files in
// mac_cwd: the errors are the user's to fix, so they are the answer,
// not a failure of the call.
func (s *hostService) ValidateProject(_ context.Context, req *hostv1.ValidateProjectRequest) (*hostv1.ValidateProjectResponse, error) {
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return nil, err
	}
	return s.configs.validate(req.GetMacCwd()), nil
}

// validate parses the config files in macCwd as a start would, and
// checks no service takes a hostname devm keeps for itself.
func (pc *projectConfigs) validate(macCwd string) *hostv1.ValidateProjectResponse {
	parsed, err := config.Load(macCwd)
	if err == nil {
		err = RejectReservedHostname(parsed, pc.ident.TLD)
	}
	if err != nil {
		return &hostv1.ValidateProjectResponse{Errors: []string{err.Error()}}
	}
	return &hostv1.ValidateProjectResponse{Services: proto.Int32(int32(parsed.Services.Len()))}
}

// RunFunction answers what `devm run` runs on the Mac (projectConfigs.
// runFunction), saying first when it waits for the project's lock.
func (s *hostService) RunFunction(req *hostv1.RunFunctionRequest, stream hostv1.HostService_RunFunctionServer) error {
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if req.GetFunction() == "" {
		return status.Error(codes.InvalidArgument, "function required")
	}
	if err := checkMacCwd(req.GetMacCwd()); err != nil {
		return err
	}
	resp, err := s.configs.runFunction(req, func(text string) error {
		return stream.Send(&hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Waiting{Waiting: &hostv1.Waiting{Text: text}}})
	})
	if err != nil {
		return err
	}
	return stream.Send(&hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Result{Result: resp}})
}

// runFunction is req's function from the project's approved config:
// the approved scripts, and the script that sources them from the
// directory its first argument names (the CLI's, where it writes them)
// and calls the function in the project folder with the approved env.
// Only approved code runs: the working copy is refused when it differs
// from the approval, and the scripts are the approved bytes, never the
// working copy, which the guest can rewrite. waiting is told what holds
// the project's lock, when something does.
func (pc *projectConfigs) runFunction(req *hostv1.RunFunctionRequest, waiting func(text string) error) (*hostv1.RunFunctionResponse, error) {
	project, macCwd := req.GetProject(), req.GetMacCwd()
	files, err := pc.approvedFiles(project, macCwd, waiting)
	if err != nil {
		return nil, opStatus(err)
	}
	approved, err := config.Parse(macCwd, files)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, fmt.Errorf("%w: %w", errApprovedConfigInvalid, err).Error())
	}
	if err := runFunctionDefined(approved.Functions, req.GetFunction(), macCwd, files.DevmSH != nil || files.DevmMeSH != nil); err != nil {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	script, err := scriptfile.RenderWrapper(scriptfile.WrapperInput{
		FunctionName:  req.GetFunction(),
		Env:           runEnv(approved, macCwd),
		PathPrepend:   approved.Path,
		Cwd:           macCwd,
		ScriptsDirArg: true,
	})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	resp := &hostv1.RunFunctionResponse{Script: []byte(script)}
	for _, f := range []struct {
		name string
		body []byte
	}{{scriptfile.DevmSH, files.DevmSH}, {scriptfile.DevmMeSH, files.DevmMeSH}} {
		if f.body != nil {
			resp.Files = append(resp.Files, &hostv1.ApprovedFile{Name: f.name, Content: f.body})
		}
	}
	return resp, nil
}

// approvedFiles is project's approved config files, read under its lock
// as every reader of the approve store does, refused unless the folder
// is the project's and its files match the approval. waiting is told
// what holds the lock, when something does (ProjectLocks.LockWaiting).
func (pc *projectConfigs) approvedFiles(project, macCwd string, waiting func(text string) error) (schema.ConfigFiles, error) {
	unlock, err := pc.locks.LockWaiting(project, waiting)
	if err != nil {
		return schema.ConfigFiles{}, err
	}
	defer unlock()
	if err := folderBindingError(CheckFolderBinding(pc.ident, project, macCwd, DaemonFolderSkip)); err != nil {
		return schema.ConfigFiles{}, err
	}
	files, err := approvedConfigFiles(pc.ident, project, macCwd)
	if err := approvedConfigError(err); err != nil {
		return schema.ConfigFiles{}, err
	}
	return files, nil
}

// runFunctionDefined refuses fn unless the approved devm.sh / devm.me.sh
// define it. available is the merged function set; scriptsApproved
// tells "neither file is approved" from "approved but declares no
// top-level function".
func runFunctionDefined(available []string, fn, projectRoot string, scriptsApproved bool) error {
	if !scriptsApproved {
		return fmt.Errorf("no devm.sh in %s — nothing to run", projectRoot)
	}
	if len(available) == 0 {
		return fmt.Errorf("devm.sh in %s defines no functions", projectRoot)
	}
	for _, a := range available {
		if a == fn {
			return nil
		}
	}
	sorted := append([]string(nil), available...)
	sort.Strings(sorted)
	return fmt.Errorf("function %q not found; available: %s", fn, strings.Join(sorted, ", "))
}

// runEnv is the env a function runs in on the Mac: the approved env
// without its secret entries (scripts see no secret value on either
// side), WORKSPACE as the project folder and DEVM_SIDE=host.
func runEnv(cfg schema.Config, projectRoot string) map[string]string {
	env := make(map[string]string, len(cfg.Env)+2)
	for k, v := range cfg.Env {
		if v.IsSecret() {
			continue
		}
		env[k] = v.Literal
	}
	env["WORKSPACE"] = projectRoot
	env["DEVM_SIDE"] = "host"
	return env
}
