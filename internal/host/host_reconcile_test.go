package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/sshkeys"
	"github.com/mdubb86/devm/internal/volimage"
)

// fakeIronProxy records the iron-proxy respawns a reconcile asks for.
type fakeIronProxy struct {
	reqs     []applyIronProxyRequest
	revived  bool
	warnings []string
	err      error
	// during, when set, runs inside the respawn.
	during func()
}

func (f *fakeIronProxy) applyIronProxyLocked(_ context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error) {
	if f.during != nil {
		f.during()
	}
	f.reqs = append(f.reqs, req)
	return applyIronProxyResponse{Revived: f.revived, Warnings: f.warnings}, f.err
}

// fakeSessionsGuest answers the session listing with stdout, or fails
// it with err.
type fakeSessionsGuest struct {
	stdout string
	err    error
	runs   int
}

func (g *fakeSessionsGuest) Run(_ context.Context, _ string, c guestexec.Command) (int, error) {
	g.runs++
	if g.err != nil {
		return -1, g.err
	}
	if c.Stdout != nil {
		_, _ = io.WriteString(c.Stdout, g.stdout)
	}
	return 0, nil
}

// hostReconcileHome points HOME at a fresh, short directory (its
// socket path must fit) with the daemon's runtime dir and CA root in
// it.
func hostReconcileHome(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-reconcile-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	createTestCA(t)
}

// hostReconciler is a reconciler for project p whose VM is running when
// running is true, with a healthy iron-proxy and fakes for everything
// that would reach the guest.
func hostReconciler(t *testing.T, running bool) (*reconciler, *fakeApply, *fakeIronProxy, *fakeSessionsGuest) {
	t.Helper()
	apply, ip, guest := &fakeApply{}, &fakeIronProxy{warnings: []string{"respawn warning"}}, &fakeSessionsGuest{}
	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, apply, &fakePackages{}, &fakeTartList{running: running, vmName: "p"}, healthyIronProxySupervisor(t, "p"), nil)
	rc.ironProxy, rc.guest = ip, guest
	return rc, apply, ip, guest
}

// reconcileHost serves a host whose reconciles run with rc, and
// returns its client.
func reconcileHost(t *testing.T, rc *reconciler) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{reg: rc.starts, reconciler: rc, watch: newTestHub()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// baselineAndApproval records baseline as p's applied config and
// approves approvedYAML; it returns p's folder.
func baselineAndApproval(t *testing.T, baseline, approvedYAML string) string {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: parseTestConfig(t, baseline)}))
	projDir, _ := approvedProject(t, "p", approvedYAML)
	return projDir
}

// reconcileTestIP is the address the operator gives these tests'
// reconciles.
const reconcileTestIP = "127.42.0.3"

func reconcileReq(macCwd string) *hostv1.ReconcileProjectRequest {
	return &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: macCwd, ProjectIp: reconcileTestIP}
}

// The host makes the project's ssh keys when they are missing and gives
// them to the live apply: the CLI has no part in it.
func TestReconcileProject_GeneratesKeysHostSide(t *testing.T) {
	hostReconcileHome(t)
	registerFakeSoftnet(t, "p")
	projDir := baselineAndApproval(t, "project:\n  name: p\nenv:\n  FOO: old\n", "project:\n  name: p\nenv:\n  FOO: new\n")
	rc, apply, _, _ := hostReconciler(t, true)
	keyDir := sshkeys.ProjectDir(identity.Prod, "p")
	require.NoDirExists(t, keyDir)

	_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
	require.NoError(t, err)

	authPub, err := os.ReadFile(filepath.Join(keyDir, "id_ed25519.pub"))
	require.NoError(t, err)
	hostPub, err := os.ReadFile(filepath.Join(keyDir, "ssh_host_ed25519_key.pub"))
	require.NoError(t, err)
	hostPriv, err := os.ReadFile(filepath.Join(keyDir, "ssh_host_ed25519_key"))
	require.NoError(t, err)
	require.True(t, apply.called)
	assert.Equal(t, authPub, apply.lastSSHAuthPub)
	assert.Equal(t, hostPub, apply.lastSSHHostPub)
	assert.Equal(t, hostPriv, apply.lastSSHHostPriv)
}

// A live change comes back applied, each change as the report shows it.
func TestReconcileProject_ReportsTheLiveChanges(t *testing.T) {
	hostReconcileHome(t)
	registerFakeSoftnet(t, "p")
	projDir := baselineAndApproval(t, "project:\n  name: p\nenv:\n  FOO: old\n", "project:\n  name: p\nenv:\n  FOO: new\n")
	rc, _, ip, guest := hostReconciler(t, true)

	resp, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
	require.NoError(t, err)

	assert.Equal(t, hostv1.SandboxState_SANDBOX_STATE_RUNNING, resp.GetSandboxState())
	require.Len(t, resp.GetApplied(), 1)
	want := &hostv1.ReconcileChange{
		Kind: "env_change", Key: proto.String("FOO"), Old: proto.String("old"), New: proto.String("new"),
		Summary: `~ env: .FOO: "old" → "new"`,
	}
	assert.True(t, proto.Equal(want, resp.GetApplied()[0]), "got %v", resp.GetApplied()[0])
	assert.Empty(t, resp.GetAppliedIronProxy())
	assert.Nil(t, resp.RecreateReason)
	assert.Empty(t, ip.reqs, "no egress change, no respawn")
	assert.Zero(t, guest.runs, "no recreate, no session listing")
	// The fake softnet does not answer the contract probe.
	require.NotNil(t, resp.GetSoftnetDrift())
	assert.Nil(t, resp.GetSoftnetDrift().RemoteSha, "softnet did not answer")
	assert.Contains(t, resp.GetSoftnetDrift().GetMessage(), "softnet(p): subprocess is running an older contract (sha=unreachable")
	assert.Contains(t, resp.GetSoftnetDrift().GetMessage(), "cd "+projDir+" && devm stop && devm start")
}

// A change only a recreate applies names the recreate it needs, and the
// guest sessions it would hang up; the restart and the teardown changes
// are listed apart.
func TestReconcileProject_RecreateReasonAndSessions(t *testing.T) {
	for name, tc := range map[string]struct {
		approved    string
		wantReason  hostv1.RecreateReason
		wantRestart []string
		wantDestroy []string
	}{
		"restart": {
			approved:    "project:\n  name: p\nmemory: 8G\n",
			wantReason:  hostv1.RecreateReason_RECREATE_REASON_RESTART,
			wantRestart: []string{"memory_change"},
		},
		"teardown": {
			approved:    "project:\n  name: p\nmemory: 8G\ndocker:\n  enabled: true\n",
			wantReason:  hostv1.RecreateReason_RECREATE_REASON_TEARDOWN,
			wantRestart: []string{"memory_change"},
			wantDestroy: []string{"docker_enabled_change"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			hostReconcileHome(t)
			projDir := baselineAndApproval(t, "project:\n  name: p\n", tc.approved)
			rc, apply, _, guest := hostReconciler(t, true)
			guest.stdout = "42 bash pts/0 devm\n77 claude pts/1 devm\n"

			resp, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
			require.NoError(t, err)

			require.NotNil(t, resp.RecreateReason)
			assert.Equal(t, tc.wantReason, resp.GetRecreateReason())
			assert.Equal(t, tc.wantRestart, changeKindNames(resp.GetRestartRequired()))
			assert.Equal(t, tc.wantDestroy, changeKindNames(resp.GetRecreateRequired()))
			assert.True(t, proto.Equal(&hostv1.GuestSession{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"}, resp.GetSessions()[0]))
			assert.Len(t, resp.GetSessions(), 2)
			assert.False(t, apply.called, "nothing applies live")
		})
	}
}

// A size lowered below its image's is refused by the reconcile itself,
// running VM or stopped, before it offers the restart whose start would
// refuse it with the VM already down; nothing is applied.
func TestReconcileProject_RefusesALoweredSize(t *testing.T) {
	for name, running := range map[string]bool{"running": true, "stopped": false} {
		t.Run(name, func(t *testing.T) {
			hostReconcileHome(t)
			imgs := newFakeVolumeImages()
			imgs.images["data"] = volimage.Image{Name: "data", Path: "/imgs/data.img", UUID: "uuid-data", CapBytes: 6 * gib}
			useFakeVolumeImages(t, imgs)
			projDir := baselineAndApproval(t,
				"project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data, size: 6G}\n",
				"project:\n  name: p\nenv:\n  FOO: x\nvolumes:\n  data: {path: /var/lib/data, size: 3G}\n")
			rc, apply, ip, _ := hostReconciler(t, running)

			_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))

			requireStatus(t, err, codes.InvalidArgument, "volume data: size 3G is below the image's 6G; volumes can't shrink")
			assert.False(t, apply.called, "nothing applies live")
			assert.Empty(t, ip.reqs)
			assert.Empty(t, imgs.ensured, "no image is made or grown")
		})
	}
}

func changeKindNames(cs []*hostv1.ReconcileChange) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.GetKind())
	}
	return out
}

// The session listing only feeds the prompt's warning: when it fails
// the reconcile still answers, without sessions, and the failure is
// logged.
func TestReconcileProject_SessionListingFailureIsLogged(t *testing.T) {
	hostReconcileHome(t)
	projDir := baselineAndApproval(t, "project:\n  name: p\n", "project:\n  name: p\ndocker:\n  enabled: true\n")
	rc, _, _, guest := hostReconciler(t, true)
	guest.err = errors.New("guest agent gone")
	errs := captureDaemonErrors(t)

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	assert.Equal(t, hostv1.RecreateReason_RECREATE_REASON_TEARDOWN, resp.GetRecreateReason())
	assert.Empty(t, resp.GetSessions())
	assert.Contains(t, errs.String(), "guest agent gone")
}

// A stopped VM has no sessions to list: its recreate is offered without
// asking the guest.
func TestReconcileProject_StoppedVMListsNoSessions(t *testing.T) {
	hostReconcileHome(t)
	projDir := baselineAndApproval(t, "project:\n  name: p\n", "project:\n  name: p\ndocker:\n  enabled: true\n")
	rc, _, _, guest := hostReconciler(t, false)

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	assert.Equal(t, hostv1.SandboxState_SANDBOX_STATE_STOPPED, resp.GetSandboxState())
	assert.Equal(t, hostv1.RecreateReason_RECREATE_REASON_TEARDOWN, resp.GetRecreateReason())
	assert.Zero(t, guest.runs)
}

// A project that was approved but never started has no VM: the
// reconcile applies nothing and offers no recreate.
func TestReconcileProject_AbsentVM(t *testing.T) {
	hostReconcileHome(t)
	projDir, _ := approvedProject(t, "p", "project:\n  name: p\nenv:\n  FOO: x\n")
	rc, _, _, _ := hostReconciler(t, true)
	rc.tr = noVMs{}

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	assert.True(t, proto.Equal(&hostv1.ReconcileProjectResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_ABSENT}, resp), "got %v", resp)
}

// A stopped VM's egress changes wait for its next start like every
// other change: nothing respawns iron-proxy for a VM that is off.
func TestReconcileProject_StoppedVMSecretChangeTouchesNoIronProxy(t *testing.T) {
	hostReconcileHome(t)
	devmYAML := "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	projDir, base := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	rc, _, ip, _ := hostReconciler(t, false)

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	assert.Empty(t, ip.reqs)
	assert.Empty(t, resp.GetAppliedIronProxy())
	assert.Equal(t, []string{"secret_change"}, changeKindNames(resp.GetPending()))
	assert.Equal(t, "~ secret rotated: tok", resp.GetPending()[0].GetSummary())
}

// An egress change on a running VM respawns iron-proxy, reported under
// the egress heading with whether the respawn revived it, and the
// respawn's warnings reach the caller.
func TestReconcileProject_RespawnsIronProxyForAnEgressChange(t *testing.T) {
	hostReconcileHome(t)
	devmYAML := "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	projDir, base := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	rc, _, ip, _ := hostReconciler(t, true)
	ip.revived = true

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	require.Len(t, ip.reqs, 1)
	assert.Equal(t, applyIronProxyRequest{Name: "p", MacCwd: projDir, ProjectIP: reconcileTestIP}, ip.reqs[0], "a respawn without an origin change records no origin")
	assert.Equal(t, []string{"secret_change"}, changeKindNames(resp.GetAppliedIronProxy()))
	assert.Equal(t, "~ secret rotated: tok", resp.GetAppliedIronProxy()[0].GetSummary())
	assert.True(t, resp.GetIronProxyRevived())
	assert.Contains(t, resp.GetWarnings(), "respawn warning")
}

// A warning both the reconcile and the respawn give (a hostname another
// project holds, met by both route installs) is shown once.
func TestReconcileProject_AWarningIsShownOnce(t *testing.T) {
	hostReconcileHome(t)
	devmYAML := "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	projDir, base := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	rc, _, ip, _ := hostReconciler(t, true)
	const collision = "routes: hostname web.p.test is taken by project q"
	ip.warnings = []string{collision, "respawn warning", collision}

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	assert.Equal(t, []string{collision, "respawn warning"}, resp.GetWarnings())
}

// A reconcile waiting on the project lock while a start begins refuses
// once it gets the lock: run between the start's steps it could respawn
// iron-proxy under the start.
func TestReconcileProject_RefusesAStartThatBeganWhileItWaited(t *testing.T) {
	hostReconcileHome(t)
	projDir := baselineAndApproval(t, "project:\n  name: p\nenv:\n  FOO: old\n", "project:\n  name: p\nenv:\n  FOO: new\n")
	rc, apply, ip, _ := hostReconciler(t, true)
	unlock := rc.locks.Lock("p")

	done := make(chan error, 1)
	go func() {
		_, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
		done <- err
	}()
	require.Eventually(t, func() bool { return rc.locks.entry("p").waiting.Load() == 1 },
		5*time.Second, time.Millisecond, "the reconcile waits on the lock")
	require.NoError(t, rc.starts.beginStart("p", func() {}, noRecord))
	unlock()

	err := <-done
	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, StartRunningRefusal("p"), err.Error())
	assert.False(t, apply.called, "nothing was applied")
	assert.Empty(t, ip.reqs)
	unlockAgain, free := rc.locks.TryLock("p")
	require.True(t, free, "the refused reconcile let the lock go")
	unlockAgain()
}

// The respawn runs under the same hold of the project lock as the diff,
// so no stop or teardown can take the VM away between the two.
func TestReconcileProject_RespawnsUnderTheDiffsLock(t *testing.T) {
	hostReconcileHome(t)
	devmYAML := "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	projDir, base := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	rc, _, ip, _ := hostReconciler(t, true)
	ip.during = func() {
		unlock, free := rc.locks.TryLock("p")
		if free {
			unlock()
		}
		assert.False(t, free, "the project lock was let go before the respawn")
	}

	_, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	require.Len(t, ip.reqs, 1)
	unlock, free := rc.locks.TryLock("p")
	require.True(t, free, "the reconcile lets the lock go when it is done")
	unlock()
}

// The respawn records the approved origin only when the reconcile
// applied an origin change, which it reports twice: as the live change
// to the guest checkout, and under the egress heading as the
// credential's new scope.
func TestReconcileProject_RecordsTheOriginOnlyWithAnOriginChange(t *testing.T) {
	hostReconcileHome(t)
	gittest.Isolate(t)
	registerFakeSoftnet(t, "p")
	const gh, gl = "https://github.com/acme/x.git", "https://gitlab.example.com/acme/x.git"
	devmYAML := []byte("project:\n  name: p\nrepos:\n  main:\n    secret: gh\n")
	projDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), devmYAML, 0o644))
	gittest.Run(t, projDir, "init", "-q")
	gittest.Run(t, projDir, "remote", "add", "origin", gl)
	approved := gl
	require.NoError(t, approve.NewStore(identity.Prod).Write("p", devmYAML, nil, nil, nil, &approved, "user"))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/gh", "tok"))
	baselineOrigin := gh
	base := parseTestConfig(t, string(devmYAML))
	base.Files.Origin = &baselineOrigin
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base}))
	rc, _, ip, _ := hostReconciler(t, true)

	resp, err := rc.run(context.Background(), "p", projDir, reconcileTestIP)
	require.NoError(t, err)
	require.Len(t, ip.reqs, 1)
	require.NotNil(t, ip.reqs[0].RecordOrigin)
	assert.Equal(t, gl, *ip.reqs[0].RecordOrigin)
	assert.Contains(t, changeKindNames(resp.GetApplied()), "origin_change")
	var egress []string
	for _, c := range resp.GetAppliedIronProxy() {
		egress = append(egress, c.GetSummary())
	}
	assert.Contains(t, egress, fmt.Sprintf("~ repos.main credential: scoped to origin %q", gl))
}

// A start that begins while the reconcile holds the project lock waits
// for it: the reconcile finishes, respawn included, and the start then
// provisions from what the reconcile left.
func TestReconcileProject_AStartThatBeganMeanwhileWaits(t *testing.T) {
	hostReconcileHome(t)
	devmYAML := "project:\n  name: p\nenv:\n  TOK: !secret tok\nnetwork:\n  allow:\n    - host: api.example.com\n      secrets: [tok]\n"
	projDir, base := approvedProject(t, "p", devmYAML)
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: base, SecretHashes: map[string]string{"tok": "old-hash"}}))
	require.NoError(t, secret.NewFileBackend(identity.Prod.SecretsDir()).Set("p/tok", "rotated"))
	rc, _, ip, _ := hostReconciler(t, true)
	rc.tr = startingTartList{starts: rc.starts, t: t}

	_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
	require.NoError(t, err)
	assert.Len(t, ip.reqs, 1)
}

// startingTartList lists p running, and begins a start of p as it does.
type startingTartList struct {
	starts *StartStopRegistry
	t      *testing.T
}

func (s startingTartList) List(context.Context) ([]tart.VM, error) {
	require.NoError(s.t, s.starts.beginStart("p", func() {}, noRecord))
	return []tart.VM{{Name: "p", Running: true}}, nil
}

// A reconcile while the project's start runs is refused, with the text
// the CLI shows as-is, and applies nothing.
func TestReconcileProject_RefusedWhileStarting(t *testing.T) {
	hostReconcileHome(t)
	projDir := baselineAndApproval(t, "project:\n  name: p\nenv:\n  FOO: old\n", "project:\n  name: p\nenv:\n  FOO: new\n")
	rc, apply, _, _ := hostReconciler(t, true)
	require.NoError(t, rc.starts.beginStart("p", func() {}, noRecord))

	_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
	requireStatus(t, err, codes.FailedPrecondition, "a start is running for p")
	assert.False(t, apply.called, "a refused reconcile applies nothing")
}

// A working copy that differs from the approval is refused with the
// approval text, verbatim.
func TestReconcileProject_ApproveRequiredIsVerbatim(t *testing.T) {
	hostReconcileHome(t)
	projDir := baselineAndApproval(t, "project:\n  name: p\n", "project:\n  name: p\n")
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte("project:\n  name: p\nenv:\n  FOO: new\n"), 0o644))
	rc, _, _, _ := hostReconciler(t, true)

	_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), reconcileReq(projDir))
	requireStatus(t, err, codes.FailedPrecondition, approveRefusalMessage)
}

// A request without a folder, or with a name that would escape the
// project's paths, is refused before anything runs.
func TestReconcileProject_RejectsABadRequest(t *testing.T) {
	hostReconcileHome(t)
	rc, _, _, _ := hostReconciler(t, true)
	hc := reconcileHost(t, rc)
	for name, req := range map[string]*hostv1.ReconcileProjectRequest{
		"no folder":         {Project: "p", ProjectIp: reconcileTestIP},
		"escapes its paths": {Project: "../p", MacCwd: t.TempDir(), ProjectIp: reconcileTestIP},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := hc.ReconcileProject(t.Context(), req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
	assert.NoDirExists(t, sshkeys.ProjectDir(identity.Prod, "p"), "a refused request makes no keys")
}

// A reconcile answers with the host's revision once its writes are
// published, and a failed one carries it as a status detail.
func TestReconcileProject_CarriesSettledRevision(t *testing.T) {
	hostReconcileHome(t)
	registerFakeSoftnet(t, "p")
	projDir := baselineAndApproval(t, "project:\n  name: p\nenv:\n  FOO: old\n", "project:\n  name: p\nenv:\n  FOO: new\n")
	rc, _, _, _ := hostReconciler(t, true)
	cache := NewStateCache()
	hub := watchStores(cache, route.New(identity.Prod.TLD), newIronProxyStore())
	cache.AddProject("p")
	hc, closeHost, err := Dial(&hostService{reg: rc.starts, reconciler: rc, watch: hub})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })

	resp, err := hc.ReconcileProject(context.Background(), reconcileReq(projDir))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), resp.GetSettledRevision())

	cache.AddProject("q")
	_, err = hc.ReconcileProject(context.Background(), reconcileReq(t.TempDir()))
	require.Error(t, err)
	var settled []uint64
	for _, d := range status.Convert(err).Details() {
		if s, ok := d.(*hostv1.SettledRevision); ok {
			settled = append(settled, s.GetRevision())
		}
	}
	assert.Equal(t, []uint64{2}, settled, "the failure carries the settled revision: %v", err)
}

// A reconcile with no address is refused where it enters: the operator
// always allocates one, and the host never picks its own.
func TestReconcileProject_EmptyAddressIsInvalidArgument(t *testing.T) {
	hostReconcileHome(t)
	rc, _, _, _ := hostReconciler(t, true)
	_, err := reconcileHost(t, rc).ReconcileProject(t.Context(), &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: t.TempDir()})
	st := status.Convert(err)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Equal(t, "project_ip required", st.Message())
	assert.NoDirExists(t, sshkeys.ProjectDir(identity.Prod, "p"), "a refused request makes no keys")
}

// opStatus gives every refusal the user resolves as FailedPrecondition
// with its own text, and anything else as Internal.
func TestOpStatus(t *testing.T) {
	folderBound := &FolderBoundError{Folder: "/f", Bound: "a", Requested: "b"}
	for name, tc := range map[string]struct {
		err  error
		code codes.Code
		text string
	}{
		"approve required": {&ConflictError{Err: errApproveRequired}, codes.FailedPrecondition, approveRefusalMessage},
		"not approved":     {&ConflictError{Err: errNotApproved}, codes.FailedPrecondition, notApprovedMessage},
		"folder bound":     {&ConflictError{Err: folderBound}, codes.FailedPrecondition, folderBound.Error()},
		"precondition":     {&PreconditionError{Err: errors.New("run `devm secret set`")}, codes.FailedPrecondition, "run `devm secret set`"},
		"bad request":      {&BadRequestError{Err: errors.New("bad")}, codes.InvalidArgument, "bad"},
		"wrapped":          {fmt.Errorf("apply iron-proxy: %w", &ConflictError{Err: errors.New("origin moved")}), codes.FailedPrecondition, "origin moved"},
		"failure":          {errors.New("disk full"), codes.Internal, "disk full"},
	} {
		t.Run(name, func(t *testing.T) {
			err := opStatus(tc.err)
			assert.Equal(t, tc.code, status.Code(err))
			assert.Equal(t, tc.text, status.Convert(err).Message())
		})
	}
}
