package host

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
)

// vmHostTest is a host answering propose, VM status and the agent
// socket from identity.Prod's state under a fresh HOME. Its VMs are
// what tart lists: none. cache is its proposals' status cache, and
// proxy holds the agent socket it sets.
type vmHostTest struct {
	host  hostv1.HostServiceClient
	cache *StateCache
	proxy *ProxyServer
}

func newVMHostTest(t *testing.T) *vmHostTest {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())

	binPath := filepath.Join(t.TempDir(), "tart-fake")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\ncase \"$1\" in\n  list) echo '[]' ;;\nesac\nexit 0\n"), 0o755))
	tr := tart.New()
	tr.Path = binPath
	cache := NewStateCache()
	proxy := &ProxyServer{}
	hc, closeHost, err := Dial(&hostService{
		proposals: &proposals{ident: identity.Prod, cache: cache},
		vms:       NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, cache, nil),
		agentSock: proxy,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return &vmHostTest{host: hc, cache: cache, proxy: proxy}
}

// macProposal proposes project's files in macCwd from the Mac, as
// `devm propose` does, with reason.
func (vt *vmHostTest) macProposal(t *testing.T, project, macCwd, reason string) (*hostv1.ProposeResponse, error) {
	t.Helper()
	return vt.host.Propose(t.Context(), &hostv1.ProposeRequest{Project: project, MacCwd: macCwd, Branch: proto.String("main"), Reason: proto.String(reason)})
}

// refusedMeYAML refuses a devm.me.yaml devm will not read.
var refusedMeYAML = fmt.Sprintf("propose: devm will not read devm.me.yaml (not a regular file, or over %d bytes); replace it", config.MaxConfigFileBytes)

func TestPropose_FromMacRecordsSourceMac(t *testing.T) {
	vt := newVMHostTest(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": validDevmYAML})
	logs := captureLog(t)

	resp, err := vt.macProposal(t, "proj", macCwd, "mac-side edit")
	require.NoError(t, err)
	assert.Equal(t, "propose: recorded — changed: devm.yaml; approve it on the Mac with `devm approve`\n", resp.GetMessage())
	assert.Equal(t, []string{"propose: proj: recorded a proposal from the mac (changed: devm.yaml)"}, proposeLogLines(logs.String()))

	meta, ok, err := ReadLastProposal(identity.Prod, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "mac", meta.Source)
	assert.Equal(t, macCwd, meta.Cwd)
	assert.Equal(t, "main", meta.Branch)
	assert.Equal(t, "mac-side edit", meta.Reason)
}

func TestPropose_GuestRouteStillRecordsGuest(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)

	rr := postPropose(h, "/propose", map[string]any{"cwd": "/x"})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "guest", meta.Source)
}

// The folder the project started from is the one proposed, whatever
// mac_cwd the CLI sends.
func TestPropose_FromMacUsesTheStartedFolder(t *testing.T) {
	vt := newVMHostTest(t)
	started := projectFolder(t, map[string]string{"devm.yaml": validDevmYAML})
	vt.cache.AddProject("p")
	vt.cache.SetMacCwd("p", started)

	resp, err := vt.macProposal(t, "p", t.TempDir(), "t")
	require.NoError(t, err)
	assert.Contains(t, resp.GetMessage(), "changed: devm.yaml")
}

// proposeLogLines is the "propose:" lines of logs, without the log's
// timestamp.
func proposeLogLines(logs string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if i := strings.Index(line, "propose: "); i >= 0 {
			out = append(out, line[i:])
		}
	}
	return out
}

// No reason and no branch record none.
func TestPropose_FromMacWithoutReasonOrBranch(t *testing.T) {
	vt := newVMHostTest(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": validDevmYAML})

	_, err := vt.host.Propose(t.Context(), &hostv1.ProposeRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	meta, ok, err := ReadLastProposal(identity.Prod, "p")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Empty(t, meta.Reason)
	assert.Empty(t, meta.Branch)
}

func TestPropose_FromMacNothingChanged(t *testing.T) {
	vt := newVMHostTest(t)
	logs := captureLog(t)

	resp, err := vt.macProposal(t, "p", t.TempDir(), "t")
	require.NoError(t, err)
	assert.Equal(t, "propose: no changes since last approval — nothing to review\n", resp.GetMessage())
	assert.Empty(t, proposeLogLines(logs.String()), "a propose that records nothing logs nothing")
	_, ok, err := ReadLastProposal(identity.Prod, "p")
	require.NoError(t, err)
	assert.False(t, ok, "nothing on disk differs from the approval")
}

func TestPropose_FromMacRejectsABadRequest(t *testing.T) {
	vt := newVMHostTest(t)
	_, err := vt.macProposal(t, "a/b", t.TempDir(), "t")
	requireStatus(t, err, codes.InvalidArgument, `invalid project id "a/b"`)
	_, err = vt.macProposal(t, "p", "", "t")
	requireStatus(t, err, codes.InvalidArgument, "mac_cwd required")
}

// A devm.yaml that does not validate is the user's to fix: refused with
// the validator's text, and nothing recorded.
func TestPropose_FromMacRefusesAnInvalidDevmYAML(t *testing.T) {
	vt := newVMHostTest(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": invalidDevmYAML})

	_, err := vt.macProposal(t, "p", macCwd, "t")
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), err.Error())
	assert.Contains(t, status.Convert(err).Message(), "propose: devm.yaml")
	_, ok, err := ReadLastProposal(identity.Prod, "p")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestPropose_FromMacRefusesAConfigFileDevmWillNotRead(t *testing.T) {
	vt := newVMHostTest(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": validDevmYAML})
	require.NoError(t, os.Symlink(filepath.Join(macCwd, "missing"), filepath.Join(macCwd, "devm.me.yaml")))

	_, err := vt.macProposal(t, "p", macCwd, "t")
	requireStatus(t, err, codes.FailedPrecondition, refusedMeYAML)
}

// A read that fails is the host's failure, not "not synced yet".
func TestPropose_FromMacUnreadableFileFails(t *testing.T) {
	vt := newVMHostTest(t)
	macCwd := projectFolder(t, map[string]string{"devm.yaml": validDevmYAML})
	require.NoError(t, os.Chmod(filepath.Join(macCwd, "devm.yaml"), 0o000))

	_, err := vt.macProposal(t, "p", macCwd, "t")
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), err.Error())
	_, ok, err := ReadLastProposal(identity.Prod, "p")
	require.NoError(t, err)
	assert.False(t, ok)
}

// The guest's propose gate does not bind the Mac.
func TestPropose_FromMacIgnoresTheGuestGate(t *testing.T) {
	vt := newVMHostTest(t)
	off := false
	writeAppliedGuest(t, identity.Prod, schema.Guest{Propose: &off})
	macCwd := projectFolder(t, map[string]string{"devm.yaml": "project:\n  name: myproj\nguest:\n  propose: false\n"})

	_, err := vt.macProposal(t, "proj", macCwd, "t")
	require.NoError(t, err)
	_, ok, err := ReadLastProposal(identity.Prod, "proj")
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestVMStatus_AbsentVM(t *testing.T) {
	vt := newVMHostTest(t)

	resp, err := vt.host.VMStatus(t.Context(), &hostv1.VMStatusRequest{Project: "proj-a"})
	require.NoError(t, err)
	assert.False(t, resp.GetPresent())
	assert.False(t, resp.GetRunning())
	assert.False(t, resp.GetProvisioned())
	assert.Nil(t, resp.Pid)
	assert.Nil(t, resp.Ip)
	assert.Nil(t, resp.SoftnetDrift)
}

func TestVMStatus_RejectsABadProject(t *testing.T) {
	vt := newVMHostTest(t)
	_, err := vt.host.VMStatus(t.Context(), &hostv1.VMStatusRequest{Project: ""})
	requireStatus(t, err, codes.InvalidArgument, `invalid project id ""`)
}

func TestSetSSHAuthSock_EmptyClears(t *testing.T) {
	vt := newVMHostTest(t)
	ctx := t.Context()

	_, err := vt.host.SetSSHAuthSock(ctx, &hostv1.SetSSHAuthSockRequest{Path: "/tmp/agent.sock"})
	require.NoError(t, err)
	assert.Equal(t, "/tmp/agent.sock", vt.proxy.UserSSHAuthSock())

	_, err = vt.host.SetSSHAuthSock(ctx, &hostv1.SetSSHAuthSockRequest{Path: ""})
	require.NoError(t, err)
	assert.Equal(t, "", vt.proxy.UserSSHAuthSock())
}
