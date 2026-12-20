package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/supervisor"
)

// sessionWorld is the mutagen and tart state a mutagen-sessions check
// runs against: sessions it lists by label, pauses and terminates as
// mutagen does, VMs tart lists, and each project's applied entities.
type sessionWorld struct {
	mu         sync.Mutex
	sessions   []mutagen.SyncSession
	vms        []tart.VM
	entities   map[string][]string // a project missing here has no applied config
	restarts   map[string]bool     // projects whose VM the supervisor runs again when it exits
	starting   map[string]bool     // projects a start is provisioning
	tartErr    error
	tartLists  int
	paused     []string
	terminated []string
}

func (w *sessionWorld) fake(t *testing.T) *fakeGroundTruth {
	f := &fakeGroundTruth{}
	f.MutagenSessionsFn = func(_ context.Context, selector string) ([]mutagen.SyncSession, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		var out []mutagen.SyncSession
		for _, s := range w.sessions {
			if mutagentest.Matches(s, selector) {
				out = append(out, s)
			}
		}
		return out, nil
	}
	f.TartListFn = func(ctx context.Context) ([]tart.VM, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.tartLists++
		return w.vms, w.tartErr
	}
	f.PauseMutagenSessionFn = func(ctx context.Context, id string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.paused = append(w.paused, id)
		for i := range w.sessions {
			if w.sessions[i].ID == id {
				w.sessions[i].Paused = true
			}
		}
		return nil
	}
	f.TerminateMutagenSessionFn = func(ctx context.Context, id string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.terminated = append(w.terminated, id)
		kept := w.sessions[:0]
		for _, s := range w.sessions {
			if s.ID != id {
				kept = append(kept, s)
			}
		}
		w.sessions = kept
		return nil
	}
	f.VMRestartsOnExitFn = func(projectID string) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.restarts[projectID]
	}
	f.StartInFlightFn = func(projectID string) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.starting[projectID]
	}
	f.AppliedSessionEntitiesFn = func(projectID string) ([]string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		e, ok := w.entities[projectID]
		if !ok {
			return nil, errors.New("no applied record")
		}
		return e, nil
	}
	return f
}

// session is project's session for entity, as devm labels it.
func session(id, project, entity string, paused bool) mutagen.SyncSession {
	return mutagentest.Labelled(project, entity, mutagen.SyncSession{ID: id, Name: mutagen.SessionName(project, entity), Paused: paused})
}

// runSessionsCheck runs one pass with the mutagen daemon up.
func runSessionsCheck(t *testing.T, f *fakeGroundTruth) (bool, error) {
	t.Helper()
	cache := NewStateCache()
	cache.SetMutagenDaemonPID(1234)
	return NewMutagenSessionsCheck().Run(context.Background(), cache, f)
}

// A VM gone outside devm teardown leaves its sessions for good; the
// pass ends every one, config session included, and only those.
func TestMutagenSessionsCheck_NoVMTerminatesTheProjectsSessions(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("gone-repo", "gone", "repo", false),
			session("gone-config", "gone", syncname.ConfigSyncLabel, true),
			session("alive-repo", "alive", "repo", false),
		},
		vms: []tart.VM{{Name: "alive", Running: true}},
		entities: map[string][]string{
			"gone":  {syncname.ConfigSyncLabel, "repo"},
			"alive": {syncname.ConfigSyncLabel, "repo"},
		},
	}
	logs := captureLog(t)
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.ElementsMatch(t, []string{"gone-repo", "gone-config"}, w.terminated)
	assert.Empty(t, w.paused)
	assert.Contains(t, logs.String(), "project=gone session="+mutagen.SessionName("gone", "repo")+" action=terminate")
}

// A VM stopped outside devm stop leaves its sessions unpaused and
// redialing; the pass pauses them, without a flush (the fake has none
// to call), and leaves a running VM's sessions as they are.
func TestMutagenSessionsCheck_StoppedVMPausesUnpausedSessions(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("ff-repo", "ffbot", "repo", false),
			session("ff-config", "ffbot", syncname.ConfigSyncLabel, false),
			session("ff-data", "ffbot", "data", true),
			session("sm-repo", "shelfmates", "repo", false),
			session("sm-data", "shelfmates", "data", true),
		},
		vms: []tart.VM{{Name: "ffbot", Running: false}, {Name: "shelfmates", Running: true}},
		entities: map[string][]string{
			"ffbot":      {syncname.ConfigSyncLabel, "repo", "data"},
			"shelfmates": {syncname.ConfigSyncLabel, "repo", "data"},
		},
	}
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.ElementsMatch(t, []string{"ff-repo", "ff-config"}, w.paused)
	assert.Empty(t, w.terminated)
}

// A running VM's sessions are the start's to resume and the stop's to
// pause: the pass changes none of them, and takes no lock.
func TestMutagenSessionsCheck_RunningVMTakesNoAction(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("sm-repo", "shelfmates", "repo", false),
			session("sm-data", "shelfmates", "data", true),
		},
		vms:      []tart.VM{{Name: "shelfmates", Running: true}},
		entities: map[string][]string{"shelfmates": {syncname.ConfigSyncLabel, "repo", "data"}},
	}
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.False(t, drifted)
	assert.Empty(t, w.paused)
	assert.Empty(t, w.terminated)
	assert.Equal(t, 1, w.tartLists, "no re-check without an action")
}

// A session for a volume or repo dropped from devm.yaml stays paused
// beside the running VM for good; the pass ends it, and only it. The
// config session is never a dropped entity.
func TestMutagenSessionsCheck_EndsTheSessionOfADroppedEntity(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("pw-repo", "pieceworks", "pieceworks", false),
			session("pw-config", "pieceworks", syncname.ConfigSyncLabel, false),
			session("pw-claude", "pieceworks", "claude", true),
		},
		vms:      []tart.VM{{Name: "pieceworks", Running: true}},
		entities: map[string][]string{"pieceworks": {"pieceworks"}},
	}
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.True(t, drifted)
	assert.Equal(t, []string{"pw-claude"}, w.terminated)
	assert.Empty(t, w.paused)
}

// With no applied config to compare against, the dropped-entity step is
// skipped for that project and the reason is logged as an error, every
// pass; the VM rules still run.
func TestMutagenSessionsCheck_NoAppliedConfigSkipsOnlyTheEntityStep(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("gone-repo", "gone", "repo", false),
			session("kept-x", "kept", "x", true),
		},
		vms:      []tart.VM{{Name: "kept", Running: true}},
		entities: map[string][]string{},
	}
	errs := captureDaemonErrors(t)
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"gone-repo"}, w.terminated, "the no-VM rule still ends gone's sessions")
	assert.Contains(t, errs.String(), "project kept")
	assert.Contains(t, errs.String(), "no applied record")

	_, err = runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(errs.String(), "project kept"), "logged on every pass")
	assert.Equal(t, []string{"gone-repo"}, w.terminated)
}

// A project's first start sets its sessions up before it writes the
// baseline that names its entities: while the start holds the project,
// the pass leaves it alone and logs nothing, even with its VM gone or
// stopped; a project with no baseline outside a start is still logged.
func TestMutagenSessionsCheck_SkipsAProjectAStartIsProvisioning(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("new-repo", "new", "repo", false),
			session("new-config", "new", syncname.ConfigSyncLabel, false),
			session("bare-repo", "bare", "repo", true),
		},
		vms:      []tart.VM{{Name: "bare", Running: true}},
		entities: map[string][]string{},
		starting: map[string]bool{"new": true},
	}
	errs := captureDaemonErrors(t)
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Empty(t, w.terminated)
	assert.Empty(t, w.paused)
	assert.NotContains(t, errs.String(), "project new")
	assert.Contains(t, errs.String(), "project bare")
}

// A start that begins after the pass first read the project, but before
// it takes the project's lock, is seen under the lock.
func TestMutagenSessionsCheck_RechecksTheStartUnderTheLock(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("new-repo", "new", "repo", false)},
		entities: map[string][]string{"new": {syncname.ConfigSyncLabel, "repo"}},
		starting: map[string]bool{},
	}
	f := w.fake(t)
	reads := 0
	f.StartInFlightFn = func(projectID string) bool {
		reads++
		return reads > 1
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Equal(t, 2, reads)
	assert.Empty(t, w.terminated, "the VM is gone, but the start that now holds the project owns its sessions")
}

// A project whose lock is held (a start, stop or guest request in
// flight) is skipped for this pass without waiting; the others are not.
func TestMutagenSessionsCheck_SkipsABusyProject(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("busy-repo", "busy", "repo", false),
			session("free-repo", "free", "repo", false),
		},
		entities: map[string][]string{"busy": {"repo"}, "free": {"repo"}},
	}
	f := w.fake(t)
	unlock := f.LockProject("busy")
	defer unlock()

	logs := captureLog(t)
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Equal(t, []string{"free-repo"}, w.terminated)
	assert.Contains(t, logs.String(), "busy")
}

// A failed `tart list` leaves nothing to act on: the pass changes no
// session and says why.
func TestMutagenSessionsCheck_TartListFailureSkipsThePass(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("gone-repo", "gone", "repo", false)},
		entities: map[string][]string{"gone": {"repo"}},
		tartErr:  errors.New("tart: boom"),
	}
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tart: boom")
	assert.False(t, drifted)
	assert.Equal(t, 1, w.tartLists, "nothing is planned without the VMs")
	assert.Empty(t, w.terminated)
	assert.Empty(t, w.paused)
}

// The same when the `tart list` taken under a project's lock fails: the
// failure is the project's, logged once with it.
func TestMutagenSessionsCheck_TartListFailureUnderTheLockSkipsThePass(t *testing.T) {
	records := captureRecords(t)
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("gone-repo", "gone", "repo", false)},
		entities: map[string][]string{"gone": {"repo"}},
	}
	f := w.fake(t)
	first := f.TartListFn
	f.TartListFn = func(ctx context.Context) ([]tart.VM, error) {
		vms, err := first(ctx)
		w.mu.Lock()
		w.tartErr = errors.New("tart: boom")
		w.mu.Unlock()
		return vms, err
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Equal(t, []string{"gone"}, projectsOf(t, records(), "watchdog: mutagen sessions: project gone: tart list under its lock: tart: boom"))
	assert.Equal(t, 2, w.tartLists)
	assert.Empty(t, w.terminated)
}

// The VM state is read again once the lock is held: a start that ran
// between the first `tart list` and the lock leaves a running VM, whose
// sessions are not paused.
func TestMutagenSessionsCheck_RechecksTheVMUnderTheLock(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("ff-repo", "ffbot", "repo", false)},
		vms:      []tart.VM{{Name: "ffbot", Running: false}},
		entities: map[string][]string{"ffbot": {"repo"}},
	}
	f := w.fake(t)
	first := f.TartListFn
	f.TartListFn = func(ctx context.Context) ([]tart.VM, error) {
		vms, err := first(ctx)
		w.mu.Lock()
		w.vms = []tart.VM{{Name: "ffbot", Running: true}}
		w.mu.Unlock()
		return vms, err
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Equal(t, 2, w.tartLists)
	assert.Empty(t, w.paused)
}

// While the mutagen daemon is down (the mutagen check could not bring
// it back), the pass lists nothing: a `sync list` would start a daemon
// of its own, outside supervision.
func TestMutagenSessionsCheck_SkipsWhileTheDaemonIsDown(t *testing.T) {
	f := &fakeGroundTruth{} // any call panics
	drifted, err := NewMutagenSessionsCheck().Run(context.Background(), NewStateCache(), f)
	require.NoError(t, err)
	assert.False(t, drifted)
}

// A labelled session with no entity label is not one devm makes: the
// pass logs it as an error and does not end it for its entity.
func TestMutagenSessionsCheck_SessionWithoutAnEntityIsReported(t *testing.T) {
	odd := mutagen.SyncSession{ID: "odd", Name: "devm-kept-x", Labels: map[string]string{mutagen.ProjectLabel: "kept"}}
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{odd},
		vms:      []tart.VM{{Name: "kept", Running: true}},
		entities: map[string][]string{"kept": {"repo"}},
	}
	errs := captureDaemonErrors(t)
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Empty(t, w.terminated)
	assert.Contains(t, errs.String(), "devm-kept-x")
}

// Every action is logged with its project, session and reason.
func TestMutagenSessionsCheck_LogsEachAction(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("ff-repo", "ffbot", "repo", false)},
		vms:      []tart.VM{{Name: "ffbot", Running: false}},
		entities: map[string][]string{"ffbot": {"repo"}},
	}
	logs := captureLog(t)
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "project=ffbot session="+mutagen.SessionName("ffbot", "repo")+" action=pause reason=")
}

// The real ground truth reads a project's applied entities from its
// baseline, and says so when it cannot.
func TestRealGroundTruth_AppliedSessionEntities(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gt := &RealGroundTruth{Cfg: identity.Prod}

	var none *NoAppliedSessionEntitiesError
	_, err := gt.AppliedSessionEntities("p")
	require.ErrorAs(t, err, &none, "no baseline")

	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{}))
	_, err = gt.AppliedSessionEntities("p")
	require.ErrorAs(t, err, &none, "a baseline with no entities")

	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{ExpectedSessionLabels: []string{syncname.ConfigSyncLabel, "repo"}}))
	got, err := gt.AppliedSessionEntities("p")
	require.NoError(t, err)
	assert.Equal(t, []string{syncname.ConfigSyncLabel, "repo"}, got)
}

// The real ground truth runs the slot's mutagen: it lists by label and
// pauses and terminates by session ID.
func TestRealGroundTruth_MutagenSessionCalls(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	calls := filepath.Join(t.TempDir(), "calls")
	bin := useFakeExec(t, fakeExecSpec{
		Stdout:      map[string]string{"sync list": `[{"identifier":"s1","name":"devm-p-repo","labels":{"devm-project":"p","devm-entity":"repo"}}]`},
		CallLogPath: calls,
	})
	origEnsure := mutagenEnsureFn
	t.Cleanup(func() { mutagenEnsureFn = origEnsure })
	mutagenEnsureFn = func(string) (string, error) { return bin, nil }
	gt := &RealGroundTruth{Cfg: identity.Prod}

	sessions, err := gt.MutagenSessions(context.Background(), mutagen.ProjectSelector("p"))
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, "repo", sessions[0].Entity())

	require.NoError(t, gt.PauseMutagenSession(context.Background(), "s1"))
	require.NoError(t, gt.TerminateMutagenSession(context.Background(), "s1"))
	got, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "sync list --label-selector devm-project=p --template {{json .}}\nsync pause s1\nsync terminate s1\n", string(got))
}

// The real ground truth reads the supervisor's hold on the project's VM.
func TestRealGroundTruth_VMRestartsOnExit(t *testing.T) {
	sup := supervisor.New()
	gt := &RealGroundTruth{Sup: sup}
	assert.False(t, gt.VMRestartsOnExit("p"))
	k := supervisor.Key{ProjectID: "p", Role: supervisor.RoleVM}
	require.NoError(t, sup.Spawn(context.Background(), k, exec.Command("sleep", "30"), nil, discardOut()))
	t.Cleanup(func() { _ = sup.Stop(context.Background(), k) })
	assert.True(t, gt.VMRestartsOnExit("p"))
	assert.False(t, gt.VMRestartsOnExit("q"), "another project's VM")
}

// unlabeled is a session an earlier devm made for project: no labels,
// its guest the project's.
func unlabeled(id, project, entity string, paused bool) mutagen.SyncSession {
	return mutagen.SyncSession{ID: id, Name: mutagen.SessionName(project, entity), Paused: paused, BetaHost: guesthost.For(project)}
}

// Sessions an earlier devm made carry no labels; the watchdog finds a
// project's by their guest, and applies the VM rules to them: ended with
// no VM, paused on a stopped VM, left alone on a running one. The
// dropped-entity rule needs an entity label, so it does not apply.
// Sessions with no devm guest are no project's.
func TestMutagenSessionsCheck_UnlabeledSessionsFollowTheVMRules(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			unlabeled("gone-old", "gone", "repo", true),
			unlabeled("ff-old", "ffbot", "repo", false),
			unlabeled("sm-old", "shelfmates", "dropped", false),
			{ID: "local", Name: "theirs"},
		},
		vms:      []tart.VM{{Name: "ffbot", Running: false}, {Name: "shelfmates", Running: true}},
		entities: map[string][]string{"gone": {"repo"}, "ffbot": {"repo"}, "shelfmates": {"repo"}},
	}
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"gone-old"}, w.terminated)
	assert.Equal(t, []string{"ff-old"}, w.paused)
}

// A stopped VM the supervisor runs again (a crash, a bare tart stop, a
// guest poweroff) comes back on its own, and nothing would resume a
// session paused meanwhile: its sessions are left alone.
func TestMutagenSessionsCheck_LeavesTheSessionsOfAVMTheSupervisorRestarts(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("ff-repo", "ffbot", "repo", false), unlabeled("ff-old", "ffbot", "data", false)},
		vms:      []tart.VM{{Name: "ffbot", Running: false}},
		entities: map[string][]string{"ffbot": {"repo"}},
		restarts: map[string]bool{"ffbot": true},
	}
	drifted, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.False(t, drifted)
	assert.Empty(t, w.paused)
	assert.Empty(t, w.terminated)
}

// The same when the supervisor takes the VM over between the first look
// and the lock (a start's spawn just finished): the re-check under the
// lock sees it, and the sessions are not paused.
func TestMutagenSessionsCheck_RechecksTheSupervisorUnderTheLock(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("ff-repo", "ffbot", "repo", false)},
		vms:      []tart.VM{{Name: "ffbot", Running: false}},
		entities: map[string][]string{"ffbot": {"repo"}},
	}
	f := w.fake(t)
	calls := 0
	f.VMRestartsOnExitFn = func(string) bool {
		calls++
		return calls > 1
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Empty(t, w.paused)
}

// A VM gone from tart list is not one a respawn brings back: its
// sessions are ended even while the supervisor still holds the VM.
func TestMutagenSessionsCheck_EndsTheSessionsOfAGoneVMTheSupervisorStillHolds(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("gone-repo", "gone", "repo", false)},
		entities: map[string][]string{"gone": {"repo"}},
		restarts: map[string]bool{"gone": true},
	}
	_, err := runSessionsCheck(t, w.fake(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"gone-repo"}, w.terminated)
}

// A failed pause or terminate is logged as an error naming the project
// and session; the pass goes on with the rest and returns the first
// failure.
func TestMutagenSessionsCheck_ActionFailuresAreLoggedAndTheRestRun(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{
			session("a-1", "a", "one", false),
			session("a-2", "a", "two", false),
			session("b-1", "b", "one", false),
			session("b-2", "b", "two", false),
		},
		vms:      []tart.VM{{Name: "b", Running: false}},
		entities: map[string][]string{"a": {"one", "two"}, "b": {"one", "two"}},
	}
	f := w.fake(t)
	terminate, pause := f.TerminateMutagenSessionFn, f.PauseMutagenSessionFn
	f.TerminateMutagenSessionFn = func(ctx context.Context, id string) error {
		if id == "a-1" {
			return errors.New("terminate boom")
		}
		return terminate(ctx, id)
	}
	f.PauseMutagenSessionFn = func(ctx context.Context, id string) error {
		if id == "b-1" {
			return errors.New("pause boom")
		}
		return pause(ctx, id)
	}
	errs := captureDaemonErrors(t)
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err, "each failure is logged, not returned")
	assert.Equal(t, []string{"a-2"}, w.terminated)
	assert.Equal(t, []string{"b-2"}, w.paused)
	assert.Contains(t, errs.String(), "project=a session="+mutagen.SessionName("a", "one")+" action=terminate")
	assert.Contains(t, errs.String(), "terminate boom")
	assert.Contains(t, errs.String(), "project=b session="+mutagen.SessionName("b", "one")+" action=pause")
	assert.Contains(t, errs.String(), "pause boom")
}

// What the pass acts on is what holds under the lock: an entity added
// to the applied config after the first look is not ended.
func TestMutagenSessionsCheck_RereadsTheEntitiesUnderTheLock(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("pw-claude", "pieceworks", "claude", false)},
		vms:      []tart.VM{{Name: "pieceworks", Running: true}},
		entities: map[string][]string{"pieceworks": {"pieceworks"}},
	}
	f := w.fake(t)
	read := f.AppliedSessionEntitiesFn
	f.AppliedSessionEntitiesFn = func(projectID string) ([]string, error) {
		e, err := read(projectID)
		w.mu.Lock()
		w.entities[projectID] = []string{"pieceworks", "claude"}
		w.mu.Unlock()
		return e, err
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.Empty(t, w.terminated)
}

// Projects are handled one at a time: while the pass acts on one, no
// other project's lock is held, and every lock is free once it ends.
func TestMutagenSessionsCheck_HoldsOneProjectLockAtATime(t *testing.T) {
	w := &sessionWorld{
		sessions: []mutagen.SyncSession{session("a-1", "a", "one", false), session("b-1", "b", "one", false)},
		entities: map[string][]string{"a": {"one"}, "b": {"one"}},
	}
	f := w.fake(t)
	terminate := f.TerminateMutagenSessionFn
	f.TerminateMutagenSessionFn = func(ctx context.Context, id string) error {
		other := "b"
		if id == "b-1" {
			other = "a"
		}
		unlock, ok := f.TryLockProject(other)
		assert.True(t, ok, "%s's lock is held while acting on %s", other, id)
		if ok {
			unlock()
		}
		return terminate(ctx, id)
	}
	_, err := runSessionsCheck(t, f)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a-1", "b-1"}, w.terminated)
	for _, p := range []string{"a", "b"} {
		unlock, ok := f.TryLockProject(p)
		require.True(t, ok, "%s's lock was not released", p)
		unlock()
	}
}

// The daemon's record of running starts is what marks a start in
// flight.
func TestRealGroundTruth_StartInFlight(t *testing.T) {
	gt := &RealGroundTruth{Starts: &StartStopRegistry{}}
	assert.False(t, gt.StartInFlight("p"))
	err := gt.Starts.beginStart("p", func() {}, noRecord)
	require.NoError(t, err)
	assert.True(t, gt.StartInFlight("p"))
	assert.False(t, gt.StartInFlight("q"), "another project's start")
	gt.Starts.endStart("p")
	assert.False(t, gt.StartInFlight("p"))
}
