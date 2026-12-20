package host

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
)

// writeAppliedGuest records guest as the guest: block of proj's applied
// config — what startVM or a reconcile would have written.
func writeAppliedGuest(t *testing.T, cfg identity.Config, guest schema.Guest) {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(cfg, "proj", StateSnapshot{
		Cfg: schema.Config{Project: schema.Project{Name: "myproj"}, Guest: guest},
	}))
}

// missingAppliedConfigs is every way proj's applied-config record can
// fail to yield a guest: block. Each must make the guest gates refuse,
// even though the working-copy devm.yaml is fine.
var missingAppliedConfigs = []struct {
	name  string
	setup func(t *testing.T, cfg identity.Config)
}{
	{"absent", func(t *testing.T, cfg identity.Config) {}},
	{"unreadable", func(t *testing.T, cfg identity.Config) {
		require.NoError(t, os.MkdirAll(filepath.Join(StateDir(cfg), "proj.json"), 0o700))
	}},
	{"unparseable", func(t *testing.T, cfg identity.Config) {
		require.NoError(t, os.MkdirAll(StateDir(cfg), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(StateDir(cfg), "proj.json"), []byte("{not json"), 0o600))
	}},
}

func TestPropose_GuestGateFailsClosedWithoutAppliedConfig(t *testing.T) {
	for _, tc := range missingAppliedConfigs {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDaemonErrors(t)
			h, cfg, cache := buildProposeHandler(t)
			macCwd := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(validDevmYAML), 0o644))
			cache.AddProject("proj")
			cache.SetMacCwd("proj", macCwd)
			tc.setup(t, cfg)

			rr := postPropose(h, "/propose", map[string]any{"reason": "x"})

			assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "cannot read the applied config to check guest.propose")
			assert.Contains(t, rr.Body.String(), "devm reconcile")
			assert.Contains(t, logs.String(), "guest.propose gate for proj")
			_, ok, err := ReadLastProposal(cfg, "proj")
			require.NoError(t, err)
			assert.False(t, ok, "a refused proposal must not write attribution")
		})
	}
}

func TestPassthroughReq_GuestGateFailsClosedWithoutAppliedConfig(t *testing.T) {
	for _, tc := range missingAppliedConfigs {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureDaemonErrors(t)
			h, cfg, cache := buildPassthroughHandler(t)
			macCwd := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(validDevmYAML), 0o644))
			cache.AddProject("proj")
			cache.SetMacCwd("proj", macCwd)
			tc.setup(t, cfg)

			rr := postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60})

			assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "cannot read the applied config to check guest.passthrough")
			assert.Contains(t, rr.Body.String(), "devm reconcile")
			assert.Contains(t, logs.String(), "guest.passthrough gate for proj")
			_, ok, err := ReadPendingPassthrough(cfg, "proj")
			require.NoError(t, err)
			assert.False(t, ok, "a refused request must not record a pending window")
		})
	}
}

// TestGuestGates_GuestEditToWorkingCopyDoesNotOpenGate pins that the
// gates read the config as last applied to the sandbox: a guest that
// rewrites the synced devm.yaml to enable a gate is still refused.
func TestGuestGates_GuestEditToWorkingCopyDoesNotOpenGate(t *testing.T) {
	off := false
	const opened = "project:\n  name: myproj\nguest:\n  propose: true\n  passthrough: true\n"

	ph, cfg, cache := buildProposeHandler(t)
	writeAppliedGuest(t, cfg, schema.Guest{Propose: &off, Passthrough: &off})
	writeMacCwdFile(t, cache, "devm.yaml", opened)

	rr := postPropose(ph, "/propose", map[string]any{"reason": "x"})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "guest.propose is disabled")

	th := handlePassthroughRequestForProject(cfg, cache, "proj")
	rr = postPassthrough(th, map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "guest.passthrough is disabled")
}

// TestGuestGates_ApprovalAloneDoesNotChangeGate pins that approving a
// devm.yaml that opens a gate changes nothing until it is applied.
func TestGuestGates_ApprovalAloneDoesNotChangeGate(t *testing.T) {
	off := false
	const opened = "project:\n  name: myproj\nguest:\n  passthrough: true\n"

	h, cfg, cache := buildPassthroughHandler(t)
	writeAppliedGuest(t, cfg, schema.Guest{Passthrough: &off})
	writeMacCwdFile(t, cache, "devm.yaml", opened)
	require.NoError(t, approve.NewStore(cfg).Write("proj", []byte(opened), nil, nil, nil, nil, "user"))

	rr := postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "guest.passthrough is disabled")
}

// TestGuestGates_ReconcileAppliesGateChange pins that a reconcile of an
// approved devm.yaml carries a guest: change into the applied config, and
// the gates follow it.
func TestGuestGates_ReconcileAppliesGateChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "proj")
	t.Cleanup(func() { exposeClaims.release("proj") })
	off := false
	oldCfg := schema.Config{Project: schema.Project{Name: "myproj"}, Guest: schema.Guest{Passthrough: &off}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: oldCfg}))
	projDir, _ := setupProjectDirWithDevm(t, "proj", "project:\n  name: myproj\nguest:\n  passthrough: true\n", "")
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", projDir)
	h := handlePassthroughRequestForProject(identity.Prod, cache, "proj")

	rr := postPassthrough(h, map[string]any{"reason": "before", "duration_seconds": 60})
	require.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())

	rc := testReconciler(identity.Prod, cache, NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{},
		&fakeTartList{running: true, vmName: "proj"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "proj", projDir)
	require.NoError(t, err)

	rr = postPassthrough(h, map[string]any{"reason": "after", "duration_seconds": 60})
	assert.Equal(t, http.StatusAccepted, rr.Code, "body: %s", rr.Body.String())
}

// TestPropose_GuestListenerIgnoresClaimedMacSource pins that the source of
// a proposal comes from the listener that received it: a guest that
// claims "source": "mac" is still gated by guest.propose and, when
// allowed, recorded as the guest.
func TestPropose_GuestListenerIgnoresClaimedMacSource(t *testing.T) {
	h, cfg, cache := buildProposeHandler(t)
	off := false
	writeAppliedGuest(t, cfg, schema.Guest{Propose: &off})
	writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)

	rr := postPropose(h, "/propose", map[string]any{"source": "mac", "reason": "x"})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
	assert.Contains(t, rr.Body.String(), "guest.propose is disabled")

	writeAppliedGuest(t, cfg, schema.Guest{})
	rr = postPropose(h, "/propose", map[string]any{"source": "mac", "reason": "x"})
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	meta, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "guest", meta.Source)
}

// TestPropose_GuestListenerNeverUsesBodyCwdAsMacPath pins that a guest's
// cwd is attribution only: with no Mac cwd known for the project, a
// guest request naming a real Mac directory (and claiming to be the Mac)
// fails the precondition instead of scanning that directory.
func TestPropose_GuestListenerNeverUsesBodyCwdAsMacPath(t *testing.T) {
	h, cfg, _ := buildProposeHandler(t)
	macDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(macDir, "devm.yaml"), []byte(validDevmYAML), 0o644))

	rr := postPropose(h, "/propose", map[string]any{"source": "mac", "cwd": macDir})

	assert.Equal(t, http.StatusPreconditionFailed, rr.Code, "body: %s", rr.Body.String())
	_, ok, err := ReadLastProposal(cfg, "proj")
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestPassthroughReq_RecordsGuestWhateverTheBodyClaims pins that the
// guest-API passthrough request is always recorded as the guest's.
func TestPassthroughReq_RecordsGuestWhateverTheBodyClaims(t *testing.T) {
	h, cfg, cache := buildPassthroughHandler(t)
	writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)

	rr := postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60, "source": "mac"})
	require.Equal(t, http.StatusAccepted, rr.Code, "body: %s", rr.Body.String())

	pending, ok, err := ReadPendingPassthrough(cfg, "proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "guest", pending.Source)
}

// TestGuestGates_ReconcileOfUnapprovedWorkingCopyLeavesGate pins that a
// reconcile of a working copy that drifted from the approval — e.g. a
// guest edit synced to the Mac — is refused and leaves the gate as it
// was applied.
func TestGuestGates_ReconcileOfUnapprovedWorkingCopyLeavesGate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "proj")
	t.Cleanup(func() { exposeClaims.release("proj") })
	off := false
	oldCfg := schema.Config{Project: schema.Project{Name: "myproj"}, Guest: schema.Guest{Passthrough: &off}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: oldCfg}))
	projDir, _ := setupProjectDirWithDevm(t, "proj", "project:\n  name: myproj\nguest:\n  passthrough: false\n", "")
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"),
		[]byte("project:\n  name: myproj\nguest:\n  passthrough: true\n"), 0o644))
	cache := NewStateCache()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", projDir)

	rc := testReconciler(identity.Prod, cache, NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{},
		&fakeTartList{running: true, vmName: "proj"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "proj", projDir)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

	snap, err := ReadStateSnapshot(identity.Prod, "proj")
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.False(t, snap.Cfg.GuestPassthroughAllowed(), "the applied gate must not move")
	rr := postPassthrough(handlePassthroughRequestForProject(identity.Prod, cache, "proj"),
		map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
}

// TestGuestGates_ConfigBeingAppliedWinsWhilePresent pins that while a
// start is provisioning, the gates honour the config it is applying;
// once that record is cleared they return to the provisioned baseline.
func TestGuestGates_ConfigBeingAppliedWinsWhilePresent(t *testing.T) {
	h, cfg, cache := buildPassthroughHandler(t)
	off, on := false, true
	writeAppliedGuest(t, cfg, schema.Guest{Passthrough: &off})
	writeMacCwdFile(t, cache, "devm.yaml", validDevmYAML)
	require.NoError(t, WriteApplyingConfig(cfg, "proj", schema.Config{
		Project: schema.Project{Name: "myproj"}, Guest: schema.Guest{Passthrough: &on},
	}))

	rr := postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusAccepted, rr.Code, "body: %s", rr.Body.String())

	require.NoError(t, ClearApplyingConfig(cfg, "proj"))
	rr = postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusForbidden, rr.Code, "body: %s", rr.Body.String())
}

// TestGuestGates_ReconcileRefusedWhileConfigBeingAppliedExists pins
// that a reconcile refuses while a start's being-applied record
// exists — in flight, or left by a start that could not clear it. Applying a gate
// change then would advance only the baseline while the guest keeps
// being answered from the record, so approving guest.passthrough: false
// and reconciling would silently not close the gate.
func TestGuestGates_ReconcileRefusedWhileConfigBeingAppliedExists(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	createTestCA(t)
	registerFakeSoftnet(t, "proj")
	t.Cleanup(func() { exposeClaims.release("proj") })
	errs := captureDaemonErrors(t)
	on := true
	opened := schema.Config{Project: schema.Project{Name: "myproj"}, Guest: schema.Guest{Passthrough: &on}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: opened}))
	require.NoError(t, WriteApplyingConfig(identity.Prod, "proj", opened))
	projDir, _ := setupProjectDirWithDevm(t, "proj", "project:\n  name: myproj\nguest:\n  passthrough: false\n", "")

	rc := testReconciler(identity.Prod, NewStateCache(), NewProjectLocks(), &StartStopRegistry{}, &fakeApply{}, &fakePackages{},
		&fakeTartList{running: true, vmName: "proj"}, supervisor.New(), nil)
	_, err := reconcileForTest(rc, "proj", projDir)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.Contains(t, status.Convert(err).Message(), "devm start")
	assert.Empty(t, errs.String(), "a start in progress is not a daemon failure")
	snap, err := ReadStateSnapshot(identity.Prod, "proj")
	require.NoError(t, err)
	assert.True(t, snap.Cfg.GuestPassthroughAllowed(), "a refused reconcile must not advance the baseline")
}

// TestGuestGates_ConfigBeingAppliedAloneIsEnough pins that a project's
// first start — no baseline yet — answers guest requests from the
// config being applied.
func TestGuestGates_ConfigBeingAppliedAloneIsEnough(t *testing.T) {
	h, cfg, cache := buildPassthroughHandler(t)
	macCwd := t.TempDir()
	cache.AddProject("proj")
	cache.SetMacCwd("proj", macCwd)
	require.NoError(t, WriteApplyingConfig(cfg, "proj", schema.Config{Project: schema.Project{Name: "myproj"}}))

	rr := postPassthrough(h, map[string]any{"reason": "x", "duration_seconds": 60})
	assert.Equal(t, http.StatusAccepted, rr.Code, "body: %s", rr.Body.String())
}
