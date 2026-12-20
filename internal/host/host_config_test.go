package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

// projectFolder writes files (name to content) into a new folder and
// returns it.
func projectFolder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	return dir
}

// The host validates the working copy as `devm validate` did on the
// Mac: the same errors, word for word, and the service count when it
// is valid.
func TestValidateProject_ErrorsUnchanged(t *testing.T) {
	hc := freshHost(t)
	ctx := t.Context()
	validate := func(macCwd string) (*hostv1.ValidateProjectResponse, error) {
		return hc.ValidateProject(ctx, &hostv1.ValidateProjectRequest{MacCwd: macCwd})
	}

	valid := projectFolder(t, map[string]string{"devm.yaml": "project:\n  name: p\nservices:\n  web:\n    port: 8080\n  api:\n    port: 9090\n"})
	got, err := validate(valid)
	require.NoError(t, err)
	assert.Empty(t, got.GetErrors())
	require.NotNil(t, got.Services)
	assert.Equal(t, int32(2), got.GetServices())

	unknown := projectFolder(t, map[string]string{"devm.yaml": "project:\n  name: p\nnot_a_real_field: nope\n"})
	got, err = validate(unknown)
	require.NoError(t, err)
	assert.Equal(t, []string{unknown + `/devm.yaml: unknown field "not_a_real_field" at top-level — valid: project, base_image, docker, network, env, services, snapshots, cron, path, packages, disk, memory, cpu, swap, volumes, repos, guest, mac_services, peer_services, ssh`}, got.GetErrors())
	assert.Nil(t, got.Services)

	reserved := projectFolder(t, map[string]string{"devm.yaml": "project:\n  name: p\nservices:\n  web:\n    port: 8080\n    hostname: preview.p." + identity.Prod.TLD + "\n"})
	got, err = validate(reserved)
	require.NoError(t, err)
	assert.Equal(t, []string{`service "web": ` + route.FormatReservedPreviewCollisionError("preview.p."+identity.Prod.TLD).Error()}, got.GetErrors())
	assert.Nil(t, got.Services)

	empty := t.TempDir()
	got, err = validate(empty)
	require.NoError(t, err)
	assert.Equal(t, []string{"no devm.yaml in " + empty}, got.GetErrors())
}

func TestValidateProject_MacCwdRequired(t *testing.T) {
	hc := freshHost(t)
	_, err := hc.ValidateProject(t.Context(), &hostv1.ValidateProjectRequest{})
	requireStatus(t, err, codes.InvalidArgument, "mac_cwd required")
}

const (
	runYAML = "project:\n  name: p\npath:\n  - /opt/tools\nenv:\n  FOO: approved\n  TOKEN: !secret api_token\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [api_token]\n"
	runSH   = "build() { :; }\ndeploy() { :; }\n"
	runMeSH = "mine() { :; }\n"
)

// approveRunProject writes and approves p's config files in a new
// folder and returns it.
func approveRunProject(t *testing.T, files map[string]string) string {
	t.Helper()
	macCwd := projectFolder(t, files)
	b := func(name string) []byte {
		if body, ok := files[name]; ok {
			return []byte(body)
		}
		return nil
	}
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", b("devm.yaml"), b("devm.me.yaml"), b("devm.sh"), b("devm.me.sh"), nil, "user"))
	return macCwd
}

// runFunction asks the host for fn of p in macCwd.
func runFunction(t *testing.T, hc hostv1.HostServiceClient, macCwd, fn string) (*hostv1.RunFunctionResponse, error) {
	t.Helper()
	return runFunctionRequest(t, hc, &hostv1.RunFunctionRequest{Project: "p", Function: fn, MacCwd: macCwd})
}

// runFunctionRequest asks the host for req's function: its result, or
// the failure its stream ended with.
func runFunctionRequest(t *testing.T, hc hostv1.HostServiceClient, req *hostv1.RunFunctionRequest) (*hostv1.RunFunctionResponse, error) {
	t.Helper()
	stream, err := hc.RunFunction(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return hostStreamResult(t, stream.Recv, (*hostv1.RunFunctionEvent).GetResult)
}

// hostStreamResult receives a host stream until one of its events has a
// result, which it returns, or the stream fails, whose error it
// returns. Any other event fails t: these calls are made on a project
// nothing holds, so they never wait.
func hostStreamResult[Ev, R proto.Message](t *testing.T, recv func() (Ev, error), result func(Ev) R) (R, error) {
	t.Helper()
	for {
		ev, err := recv()
		if err != nil {
			var none R
			return none, err
		}
		if res := result(ev); res.ProtoReflect().IsValid() {
			return res, nil
		}
		t.Errorf("waited on a free project: %v", ev)
	}
}

// The host hands over everything `devm run` writes and runs: the
// approved scripts, and the script that exports the approved env with
// no secret in it, sources the scripts from the directory its first
// argument names and calls the function in the project folder. The
// script names no path of the CLI's.
func TestRunFunction_Payload(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveRunProject(t, map[string]string{"devm.yaml": runYAML, "devm.sh": runSH, "devm.me.sh": runMeSH})

	got, err := runFunction(t, hc, macCwd, "deploy")
	require.NoError(t, err)

	assert.Equal(t, "#!/usr/bin/env bash\nset -eo pipefail\n"+
		"export DEVM_SIDE=\"host\"\n"+
		"export FOO=\"approved\"\n"+
		"export WORKSPACE=\""+macCwd+"\"\n"+
		"export PATH=\"/opt/tools:$PATH\"\n"+
		"__devm_scripts=$1\n"+
		"shift\n"+
		"source \"$__devm_scripts/devm.sh\"\n"+
		"[ -f \"$__devm_scripts/devm.me.sh\" ] && source \"$__devm_scripts/devm.me.sh\"\n"+
		"unset __devm_scripts\n"+
		"cd \""+macCwd+"\"\n"+
		"deploy \"$@\"\n", string(got.GetScript()))
	require.Len(t, got.GetFiles(), 2)
	assert.Equal(t, "devm.sh", got.GetFiles()[0].GetName())
	assert.Equal(t, runSH, string(got.GetFiles()[0].GetContent()))
	assert.Equal(t, "devm.me.sh", got.GetFiles()[1].GetName())
	assert.Equal(t, runMeSH, string(got.GetFiles()[1].GetContent()))
}

// A script the approval does not have is not handed over.
func TestRunFunction_OnlyApprovedScripts(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveRunProject(t, map[string]string{"devm.yaml": runYAML, "devm.me.sh": runMeSH})

	got, err := runFunction(t, hc, macCwd, "mine")
	require.NoError(t, err)
	require.Len(t, got.GetFiles(), 1)
	assert.Equal(t, "devm.me.sh", got.GetFiles()[0].GetName())
}

// A function no approved script defines is NotFound, with the text
// `devm run` has always shown.
func TestRunFunction_UnknownFunction(t *testing.T) {
	hc := freshHost(t)
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"unknown":      {map[string]string{"devm.yaml": runYAML, "devm.sh": runSH}, `function "nope" not found; available: build, deploy`},
		"no functions": {map[string]string{"devm.yaml": runYAML, "devm.sh": "# nothing\n"}, "devm.sh in <cwd> defines no functions"},
		"no devm.sh":   {map[string]string{"devm.yaml": runYAML}, "no devm.sh in <cwd> — nothing to run"},
	} {
		t.Run(name, func(t *testing.T) {
			macCwd := approveRunProject(t, tc.files)
			_, err := runFunction(t, hc, macCwd, "nope")
			require.Equal(t, codes.NotFound, status.Code(err), "%v", err)
			assert.Equal(t, tc.want, strings.ReplaceAll(status.Convert(err).Message(), macCwd, "<cwd>"))
		})
	}
}

// Only approved code runs: a working copy that differs from the
// approval, or a project never approved, is refused with the text the
// user acts on.
func TestRunFunction_RefusesUnapproved(t *testing.T) {
	hc := freshHost(t)

	macCwd := approveRunProject(t, map[string]string{"devm.yaml": runYAML, "devm.sh": runSH})
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.sh"), []byte("build() { echo guest; }\n"), 0o644))
	_, err := runFunction(t, hc, macCwd, "build")
	requireStatus(t, err, codes.FailedPrecondition, approveRefusalMessage)
}

func TestRunFunction_RefusesNeverApproved(t *testing.T) {
	hc := freshHost(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": runYAML, "devm.sh": runSH})
	_, err := runFunction(t, hc, macCwd, "build")
	requireStatus(t, err, codes.FailedPrecondition, notApprovedMessage)
}

// An approved devm.yaml that does not parse refuses the run, saying
// why, as it did on the Mac.
func TestRunFunction_ApprovedConfigDoesNotParse(t *testing.T) {
	hc := freshHost(t)
	macCwd := approveRunProject(t, map[string]string{"devm.yaml": "project:\n  name: p\nmemory: [\n", "devm.sh": runSH})
	_, err := runFunction(t, hc, macCwd, "build")
	requireStatus(t, err, codes.FailedPrecondition, "parse approved config: parse "+macCwd+"/devm.yaml: yaml: line 3: did not find expected node content")
}

// The request must name the project, the function and the folder, by
// an absolute path.
func TestRunFunction_InvalidRequest(t *testing.T) {
	hc := freshHost(t)
	for name, req := range map[string]*hostv1.RunFunctionRequest{
		"no function":      {Project: "p", MacCwd: "/x"},
		"no mac_cwd":       {Project: "p", Function: "build"},
		"relative mac_cwd": {Project: "p", Function: "build", MacCwd: "proj"},
		"project with ..":  {Project: "..", Function: "build", MacCwd: "/x"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runFunctionRequest(t, hc, req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
}
