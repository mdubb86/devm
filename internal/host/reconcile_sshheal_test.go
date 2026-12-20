package host

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/supervisor"
)

// sshHealYAML is the approved devm.yaml these tests reconcile; their
// baseline is the config parsed from it, so the diff is empty.
const sshHealYAML = "project:\n  name: p\n"

// reconcileWithHostKey reconciles a running VM named p, whose
// approved devm.yaml is sshHealYAML, with hostPub as the guest sshd's
// host key, and the operator's address for it 127.42.0.1. Its
// iron-proxy is not running, so the reconcile respawns it; the
// returned fake holds the respawn's request.
func reconcileWithHostKey(t *testing.T, hostPub []byte) (reconcileResult, *fakeIronProxy) {
	t.Helper()
	macCwd, _ := approvedProject(t, "p", sshHealYAML)
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	ip := &fakeIronProxy{}
	rc.ironProxy = ip
	resp, _, err := rc.applyLocked(context.Background(), "p", macCwd, "127.42.0.1", projectSSHKeys{hostPub: hostPub})
	require.NoError(t, err)
	return resp, ip
}

// When a foreign sshd answers the project's address, the host reports
// the address and leaves the project on it: it allocates nothing and
// moves nothing, and its reconcile carries on there.
func TestReconcile_CrossWired_HostDoesNotAllocate(t *testing.T) {
	hostReconcileHome(t)
	resetIronProxyState(t)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: parseTestConfig(t, sshHealYAML)}))
	macCwd, _ := approvedProject(t, "p", sshHealYAML)
	before := projectInfo{ProjectIP: "127.42.0.1"}
	ironProxyState.put("p", before)
	t.Cleanup(func() { ironProxyState.del("p") })
	foreign, _ := genSigner(t)
	squatter := fakeSSHD(t, foreign)
	origAddr := sshVerifyAddr
	sshVerifyAddr = func(string) string { return squatter }
	t.Cleanup(func() { sshVerifyAddr = origAddr })
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{}, &fakeTartList{running: true, vmName: "p"}, supervisor.New(), nil)
	respawn := &fakeIronProxy{}
	rc.ironProxy = respawn
	hc, closeHost, err := Dial(&hostService{reg: rc.starts, reconciler: rc, watch: newTestHub()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })

	resp, err := hc.ReconcileProject(context.Background(), &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: macCwd, ProjectIp: "127.42.0.1"})

	require.NoError(t, err)
	require.NotNil(t, resp.CrossWiredAddress, "the host reports the cross-wired address")
	assert.Equal(t, "127.42.0.1", resp.GetCrossWiredAddress())
	assert.Empty(t, resp.GetApplied(), "the host heals nothing")
	info, _ := ironProxyState.get("p")
	assert.Equal(t, before, info, "the host leaves the project's address state alone")
	require.Len(t, respawn.reqs, 1)
	assert.Equal(t, "127.42.0.1", respawn.reqs[0].ProjectIP, "the reconcile carries on at the address it was given")
}

// TestReconcile_HealthySSH_NoHeal pins the quiet path: matching host
// key → no synthetic change, IP untouched.
func TestReconcile_HealthySSH_NoHeal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	resetIronProxyState(t)

	cfg := parseTestConfig(t, sshHealYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))
	ironProxyState.put("p", projectInfo{ProjectIP: "127.42.0.1"})
	t.Cleanup(func() { ironProxyState.del("p") })

	signer, pub := genSigner(t)
	addr := fakeSSHD(t, signer)
	origAddr := sshVerifyAddr
	sshVerifyAddr = func(string) string { return addr }
	t.Cleanup(func() { sshVerifyAddr = origAddr })

	resp, _ := reconcileWithHostKey(t, pub)
	assert.Empty(t, resp.Applied)
	assert.Nil(t, resp.CrossWiredAddress)
	info, _ := ironProxyState.get("p")
	assert.Equal(t, "127.42.0.1", info.ProjectIP)
}

// TestReconcile_InconclusiveSSH_NoHeal pins the guard: a listener
// that accepts TCP but never speaks SSH (booting guest, wedged sshd,
// raw squatter) must NOT trigger a reallocation — only a definitive
// key mismatch does.
func TestReconcile_InconclusiveSSH_NoHeal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	resetIronProxyState(t)

	cfg := parseTestConfig(t, sshHealYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: cfg}))
	ironProxyState.put("p", projectInfo{ProjectIP: "127.42.0.1"})
	t.Cleanup(func() { ironProxyState.del("p") })

	raw, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer raw.Close()
	_, pub := genSigner(t)
	origAddr := sshVerifyAddr
	sshVerifyAddr = func(string) string { return raw.Addr().String() }
	t.Cleanup(func() { sshVerifyAddr = origAddr })

	resp, _ := reconcileWithHostKey(t, pub)
	assert.Empty(t, resp.Applied, "inconclusive probe must not heal")
	assert.Nil(t, resp.CrossWiredAddress, "inconclusive probe must not report a cross-wire")
	info, _ := ironProxyState.get("p")
	assert.Equal(t, "127.42.0.1", info.ProjectIP)
}

// resetIronProxyState gives the test a fresh package-level
// ironProxyState, so entries other tests left do not leak in.
func resetIronProxyState(t *testing.T) {
	t.Helper()
	ironProxyState = newIronProxyStore()
}
