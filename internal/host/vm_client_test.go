package host

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newVMTestOps returns project operations on sup and tr.
//
// mutagenStopPhaseFn is faked to a no-op for the test's lifetime: its
// production default runs mutagen commands, which are unrelated to
// what these tests exercise. Tests that specifically want to assert
// the VM stop's mutagen wiring (e.g.
// TestVMStop_CallsMutagenStopPhaseBeforeGracefulStop) set up their own
// operations instead.
func newVMTestOps(t *testing.T, sup *supervisor.Supervisor, tr *tart.Tart) *ProjectOps {
	t.Helper()
	origMutagenStopPhaseFn := mutagenStopPhaseFn
	mutagenStopPhaseFn = func(context.Context, identity.Config, string, bool) error { return nil }
	t.Cleanup(func() { mutagenStopPhaseFn = origMutagenStopPhaseFn })
	return NewProjectOps(identity.Prod, sup, tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)
}

// newTestOps returns project operations whose tart always fails, for
// tests that call an operation directly.
func newTestOps(t *testing.T) *ProjectOps {
	t.Helper()
	tr := tart.New()
	tr.Path = "false"
	return NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)
}

// TestRequireIronProxyState_SucceedsOnceIronProxyStateExists verifies
// requireIronProxyState passes once this project's iron-proxy state
// exists.
func TestRequireIronProxyState_SucceedsOnceIronProxyStateExists(t *testing.T) {
	t.Cleanup(func() { ironProxyState.del("proj-enf") })
	ironProxyState.put("proj-enf", projectInfo{HTTPPort: 8080, HTTPSPort: 8443, DNSPort: 8053})

	require.NoError(t, newTestOps(t).requireIronProxyState(t.Context(), "proj-enf"))
}

// TestRequireIronProxyState_MissingProjectState verifies
// requireIronProxyState fails, naming the missing state, when no start
// set the project up.
func TestRequireIronProxyState_MissingProjectState(t *testing.T) {
	err := newTestOps(t).requireIronProxyState(t.Context(), "nonexistent-project")
	require.EqualError(t, err, "iron-proxy state missing — has a start set this project up?")
}

// TestBeginProvisioning_SendsPolicyForwarding verifies
// beginProvisioning flips the project's softnet control socket to
// FORWARDING and carries the full forward_targets endpoint —
// including the guest-origin ports — so `.test` resolves inside the
// guest during the provisioning window, before endProvisioning ever
// runs.
func TestBeginProvisioning_SendsPolicyForwarding(t *testing.T) {
	ops := newTestOps(t)

	sockDir, err := os.MkdirTemp("", "softnet-open")
	require.NoError(t, err)
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "c.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer ln.Close()

	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		line, _ := r.ReadString('\n')
		got <- line
	}()

	softnetState.put("proj-open", sock)
	t.Cleanup(func() { softnetState.del("proj-open") })

	// Non-zero guest-origin ports so the assertion below proves the
	// actual stashed values ride along on the wire, not just that the
	// keys are present.
	ironProxyState.put("proj-open", projectInfo{GuestHTTPPort: 39001, GuestHTTPSPort: 39002})
	t.Cleanup(func() { ironProxyState.del("proj-open") })
	t.Cleanup(func() { policyAuthority.SetMode("proj-open", ModeRestricted) })

	require.NoError(t, ops.beginProvisioning(t.Context(), "proj-open"))
	assert.Equal(t, ModePassthrough, policyAuthority.modeFor("proj-open"))

	line := <-got
	assert.Contains(t, line, `"op":"setPolicy"`)
	assert.Contains(t, line, `"policy":"FORWARDING"`)

	var msg struct {
		ForwardTargets Endpoint `json:"forward_targets"`
	}
	require.NoError(t, json.Unmarshal([]byte(line), &msg))
	assert.Equal(t, ironProxyListenAddr(39001), msg.ForwardTargets.GuestHTTP,
		"begin-provisioning must carry the guest-origin HTTP port so `.test` resolves during provisioning")
	assert.Equal(t, ironProxyListenAddr(39002), msg.ForwardTargets.GuestHTTPS,
		"begin-provisioning must carry the guest-origin HTTPS port so `.test` resolves during provisioning")
}

// TestBeginProvisioning_MissingSoftnetState verifies beginProvisioning
// fails, naming the missing socket, when the softnet control socket was
// never registered for this project (no start set it up).
func TestBeginProvisioning_MissingSoftnetState(t *testing.T) {
	ops := newTestOps(t)

	err := ops.beginProvisioning(t.Context(), "nonexistent-project")
	require.EqualError(t, err, "softnet control socket missing — has a start set this project up?")
	assert.NotEqual(t, ModePassthrough, policyAuthority.modeFor("nonexistent-project"))
}

// TestEndProvisioning_NoSoftnetStateRequired verifies endProvisioning
// restricts egress even when neither softnetState nor ironProxyState
// has an entry for the project — it changes the authority mode only:
// softnet stays in ENFORCED-behavior from beginProvisioning onward and
// is never touched here.
func TestEndProvisioning_NoSoftnetStateRequired(t *testing.T) {
	const name = "proj-no-state-at-all"
	policyAuthority.SetMode(name, ModePassthrough)
	t.Cleanup(func() { policyAuthority.SetMode(name, ModeRestricted) })

	newTestOps(t).endProvisioning(t.Context(), name)
	assert.Equal(t, ModeRestricted, policyAuthority.modeFor(name))
}

// TestVolumeSync_NoEntities_Succeeds verifies volumeSync succeeds for a
// project config with no repos or volumes —
// SetupVolumesPhase's entity loop no-ops, but SetupConfigSync still
// runs unconditionally (every project gets a config-sync session
// regardless of entities), so mutagenEnsureFn must resolve to a binary
// that answers `sync list`/`sync create` rather than a nonexistent path.
func TestVolumeSync_NoEntities_Succeeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // SetupConfigSync now writes under cfg.RuntimeDir() unconditionally

	origEnsure := mutagenEnsureFn
	bin := useFakeExec(t, fakeExecSpec{Stdout: map[string]string{
		"sync list":   "[]\n",
		"sync create": "Created session sess-fake\n",
	}})
	mutagenEnsureFn = func(string) (string, error) { return bin, nil }
	t.Cleanup(func() { mutagenEnsureFn = origEnsure })

	projDir, applied := approvedProject(t, "proj-volume-sync", "project:\n  name: proj-volume-sync\n")
	require.NoError(t, WriteApplyingConfig(identity.Prod, "proj-volume-sync", applied))
	labels, err := newTestOps(t).volumeSync(t.Context(), "proj-volume-sync", projDir)
	require.NoError(t, err)
	assert.Equal(t, []string{syncname.ConfigSyncLabel}, labels)
}

// TestVolumeSync_ExpectedLabels_SeedsCacheAndOnlyAnExistingBaseline
// pins where volumeSync records the sessions it set up: the cache
// always, and the baseline only when one exists. A project with no
// baseline never finished a start, so volume sync must not create one;
// the start records the labels it returns in the baseline it promotes.
func TestVolumeSync_ExpectedLabels_SeedsCacheAndOnlyAnExistingBaseline(t *testing.T) {
	for name, hasBaseline := range map[string]bool{"no baseline": false, "a baseline": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			origEnsure := mutagenEnsureFn
			bin := useFakeExec(t, fakeExecSpec{Stdout: map[string]string{
				"sync list":   "[]\n",
				"sync create": "Created session sess-fake\n",
			}})
			mutagenEnsureFn = func(string) (string, error) { return bin, nil }
			t.Cleanup(func() { mutagenEnsureFn = origEnsure })

			ops := newTestOps(t)
			cache := ops.cache

			const projectName = "proj-labels"
			projDir, applied := approvedProject(t, projectName, "project:\n  name: proj-labels\n")
			require.NoError(t, WriteApplyingConfig(identity.Prod, projectName, applied))
			if hasBaseline {
				require.NoError(t, WriteStateSnapshot(identity.Prod, projectName, StateSnapshot{Cfg: applied, MacCwd: projDir}))
			}
			cache.AddProject(projectName)

			labels, err := ops.volumeSync(t.Context(), projectName, projDir)
			require.NoError(t, err)
			assert.Equal(t, []string{syncname.ConfigSyncLabel}, labels)
			assert.Equal(t, []string{syncname.ConfigSyncLabel}, cache.MutagenExpectedLabels(projectName))

			snap, err := ReadStateSnapshot(identity.Prod, projectName)
			require.NoError(t, err)
			if !hasBaseline {
				assert.Nil(t, snap, "volume sync must not create a baseline")
				return
			}
			require.NotNil(t, snap)
			assert.Equal(t, []string{syncname.ConfigSyncLabel}, snap.ExpectedSessionLabels)
			assert.Equal(t, projDir, snap.MacCwd, "the rest of the baseline is kept")
		})
	}
}

// TestRepoClone_NoEntities_Succeeds verifies repoClone succeeds for a
// project config with no repos — SetupReposPhase's entity loop no-ops,
// so it never needs to reach a live guest.
func TestRepoClone_NoEntities_Succeeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	projDir, applied := approvedProject(t, "proj-repo-clone", "project:\n  name: proj-repo-clone\n")
	require.NoError(t, WriteApplyingConfig(identity.Prod, "proj-repo-clone", applied))
	require.NoError(t, newTestOps(t).repoClone(t.Context(), "proj-repo-clone", projDir))
}

// provisioningSteps are the provisioning steps that read the config
// the start recorded, each called as the runner calls it.
var provisioningSteps = map[string]func(ops *ProjectOps, ctx context.Context, name, macCwd string) error{
	"volume sync": func(ops *ProjectOps, ctx context.Context, name, macCwd string) error {
		_, err := ops.volumeSync(ctx, name, macCwd)
		return err
	},
	"repo clone": func(ops *ProjectOps, ctx context.Context, name, macCwd string) error {
		return ops.repoClone(ctx, name, macCwd)
	},
}

// TestProvisioning_FollowsTheStartNotTheWorkingCopy pins that volume
// sync and repo clone provision the config the start recorded: a
// devm.yaml edited, or a newer approval, after the start began neither
// fails the start nor skews it.
func TestProvisioning_FollowsTheStartNotTheWorkingCopy(t *testing.T) {
	for step, run := range provisioningSteps {
		t.Run(step, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			useNoopMutagen(t)
			projDir, cfg := approvedProject(t, "proj-mid", "project:\n  name: proj-mid\n")
			require.NoError(t, WriteApplyingConfig(identity.Prod, "proj-mid", cfg))
			url := "https://example.com/new.git"
			newer := "project:\n  name: proj-mid\nrepos:\n  app: {}\n  lib:\n    url: " + url + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(projDir, "devm.yaml"), []byte(newer), 0o644))
			require.NoError(t, run(newTestOps(t), t.Context(), "proj-mid", projDir))

			require.NoError(t, approve.NewStore(identity.Prod).Write("proj-mid", []byte(newer), nil, nil, nil, nil, "user"))
			require.NoError(t, run(newTestOps(t), t.Context(), "proj-mid", projDir))
		})
	}
}

// TestProvisioning_RefusesWithoutAStartInProgress pins that both steps
// refuse when no start has recorded the config it is applying.
func TestProvisioning_RefusesWithoutAStartInProgress(t *testing.T) {
	for step, run := range provisioningSteps {
		t.Run(step, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			projDir, _ := approvedProject(t, "proj-none", "project:\n  name: proj-none\n")
			err := run(newTestOps(t), t.Context(), "proj-none", projDir)
			var precondition *PreconditionError
			require.ErrorAs(t, err, &precondition)
			assert.Contains(t, err.Error(), "no start in progress")
		})
	}
}

// useNoopMutagen points the daemon's mutagen at a fake that answers
// the config-sync calls every volume-sync makes.
func useNoopMutagen(t *testing.T) {
	t.Helper()
	orig := mutagenEnsureFn
	bin := useFakeExec(t, fakeExecSpec{Stdout: map[string]string{
		"sync list":   "[]\n",
		"sync create": "Created session sess-fake\n",
	}})
	mutagenEnsureFn = func(string) (string, error) { return bin, nil }
	t.Cleanup(func() { mutagenEnsureFn = orig })
}
