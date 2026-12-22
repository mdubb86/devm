package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startCallLog records, in order, the ops and guest commands one start
// makes, shared by the fake ops and the fake guest so their calls
// interleave as they happened.
type startCallLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *startCallLog) add(call string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *startCallLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

// fakeStartOps implements startOps, recording each call.
type fakeStartOps struct {
	log    *startCallLog
	status vmState
	// statusEntered, when set, closes when vmStatus is called; vmStatus
	// then blocks until its ctx ends.
	statusEntered chan struct{}
	cfg           schema.Config
	// approved, when set, is what approvedConfig answers; otherwise cfg.
	approved *schema.Config
	// approvedErr, when set, is approvedConfig's refusal.
	approvedErr error
	warnings    []string
	// liveCtx records, per call name, whether its ctx was live.
	mu      sync.Mutex
	liveCtx map[string]bool
	sock    *string
	// sockErr, when set, is setSSHAuthSock's failure.
	sockErr error
	// stopErr, when set, is stopVM's failure.
	stopErr error
	// deleteErr, when set, is deleteVM's failure.
	deleteErr error
	// mountErr, when set, is mountVolumes' failure.
	mountErr error
	// destroySteps, when set, is what destroyProjectSteps answers.
	destroySteps []stopStep
	// locked is whether lockProject's lock is held.
	locked bool
	// onStartVM and onStop, when set, run inside those calls.
	onStartVM func()
	onStop    func()
	// givenIPs are the addresses startVM and applyIronProxy were given.
	givenIPs []string
}

func (f *fakeStartOps) record(ctx context.Context, call string) {
	f.log.add(call)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveCtx == nil {
		f.liveCtx = map[string]bool{}
	}
	f.liveCtx[call] = ctx.Err() == nil
}

func (f *fakeStartOps) approvedConfig(ctx context.Context, _, _ string) (schema.Config, error) {
	f.record(ctx, "approvedConfig")
	if f.approvedErr != nil {
		return schema.Config{}, f.approvedErr
	}
	if f.approved != nil {
		return *f.approved, nil
	}
	return f.cfg, nil
}

func (f *fakeStartOps) vmStatus(ctx context.Context, _ string) (vmState, error) {
	f.record(ctx, "vmStatus")
	if f.statusEntered != nil {
		close(f.statusEntered)
		<-ctx.Done()
		return vmState{}, ctx.Err()
	}
	return f.status, nil
}

func (f *fakeStartOps) startVM(ctx context.Context, req VMStartRequest) (VMStartResponse, error) {
	f.record(ctx, "startVM")
	f.mu.Lock()
	f.givenIPs = append(f.givenIPs, req.ProjectIP)
	f.mu.Unlock()
	if f.onStartVM != nil {
		f.onStartVM()
	}
	return VMStartResponse{Cfg: f.cfg, Warnings: f.warnings}, nil
}

func (f *fakeStartOps) applyIronProxy(ctx context.Context, req applyIronProxyRequest) (applyIronProxyResponse, error) {
	f.record(ctx, "applyIronProxy")
	f.mu.Lock()
	f.givenIPs = append(f.givenIPs, req.ProjectIP)
	f.mu.Unlock()
	return applyIronProxyResponse{Cfg: f.cfg, Warnings: f.warnings}, nil
}

// addresses lists the address each startVM and applyIronProxy call was
// given, in order.
func (f *fakeStartOps) addresses() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.givenIPs...)
}

func (f *fakeStartOps) requireIronProxyState(ctx context.Context, _ string) error {
	f.record(ctx, "requireIronProxyState")
	return nil
}

func (f *fakeStartOps) beginProvisioning(ctx context.Context, _ string) error {
	f.record(ctx, "beginProvisioning")
	return nil
}

func (f *fakeStartOps) mountVolumes(ctx context.Context, _, _ string) error {
	f.record(ctx, "mountVolumes")
	return f.mountErr
}

func (f *fakeStartOps) repoClone(ctx context.Context, _, _ string) error {
	f.record(ctx, "repoClone")
	return nil
}

func (f *fakeStartOps) endProvisioning(ctx context.Context, _ string) {
	f.record(ctx, "endProvisioning")
}

func (f *fakeStartOps) stopVM(ctx context.Context, _ string, destroy bool) error {
	f.record(ctx, fmt.Sprintf("stopVM(destroy=%v)", destroy))
	if f.onStop != nil {
		f.onStop()
	}
	return f.stopErr
}

func (f *fakeStartOps) deleteVM(ctx context.Context, _ string) error {
	f.record(ctx, "deleteVM")
	return f.deleteErr
}

func (f *fakeStartOps) lockProject(string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.locked = true
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.locked = false
	}
}

// holdsLock reports whether the project lock is held.
func (f *fakeStartOps) holdsLock() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.locked
}

// destroyProjectSteps answers f.destroySteps when set; otherwise a
// teardown tail whose VM steps are the fake's own calls, as
// ProjectOps' are its own, and whose baseline step removes the real
// baseline.
func (f *fakeStartOps) destroyProjectSteps() []stopStep {
	if f.destroySteps != nil {
		return f.destroySteps
	}
	return []stopStep{
		{label: stopVMLabel, run: func(ctx context.Context, name string) error {
			if err := f.stopVM(ctx, name, true); err != nil {
				return fmt.Errorf("stop VM %s: %w", name, err)
			}
			return nil
		}},
		{label: "deleting the vm", run: f.deleteVM},
		{label: "removing the baseline", run: func(_ context.Context, name string) error {
			return RemoveStateCfg(identity.Prod, name)
		}},
		{label: "removing the last start", run: func(ctx context.Context, _ string) error {
			f.record(ctx, "removeLastStart")
			return nil
		}},
	}
}

func (f *fakeStartOps) sshBundleFields(ctx context.Context, _ schema.Config) (devmbundle.SSHBundleFields, error) {
	f.record(ctx, "sshBundleFields")
	return devmbundle.SSHBundleFields{}, errors.New("not used by these tests")
}

func (f *fakeStartOps) setSSHAuthSock(ctx context.Context, sock string) error {
	f.record(ctx, "setSSHAuthSock")
	if f.sockErr != nil {
		return f.sockErr
	}
	f.sock = &sock
	return nil
}

// scriptPhases names the provisioning scripts in the order a start
// runs them.
var scriptPhases = []string{"RunBundle", "RunUser", "RunEnforced"}

// fakeStartGuest implements guestexec.GuestExec for a start: it answers
// the readiness, devm.target, dirty-marker and first-boot probes, and
// records each provisioning script as "<phase> exec".
type fakeStartGuest struct {
	log          *startCallLog
	targetActive bool
	dirty        bool
	scripts      int
	// onScript, when set, runs a provisioning script in place of
	// succeeding at once.
	onScript func(ctx context.Context, phase string, c guestexec.Command) (int, error)
	mu       sync.Mutex
	commands []guestexec.Command
}

func (g *fakeStartGuest) Run(ctx context.Context, _ string, c guestexec.Command) (int, error) {
	g.mu.Lock()
	g.commands = append(g.commands, c)
	g.mu.Unlock()
	argv := strings.Join(c.Argv, " ")
	switch {
	case argv == "true":
		g.log.add("guest true")
		return 0, nil
	case argv == "systemctl is-active devm.target":
		g.log.add("probe devm.target")
		if g.targetActive {
			return 0, nil
		}
		return 3, nil
	case argv == "test -f /run/devm/provisioning":
		g.log.add("probe dirty")
		if g.dirty {
			return 0, nil
		}
		return 1, nil
	case argv == "test -f /var/lib/devm/provisioned":
		return 1, nil
	case len(c.Argv) == 3 && c.Argv[0] == "bash" && c.Argv[1] == "-c":
		phase := scriptPhases[g.scripts]
		g.scripts++
		g.log.add(phase + " exec")
		if c.Stdin != nil {
			if _, err := io.Copy(io.Discard, c.Stdin); err != nil {
				return -1, err
			}
		}
		if g.onScript != nil {
			return g.onScript(ctx, phase, c)
		}
		return 0, nil
	}
	return -1, fmt.Errorf("fake guest: unexpected command %q", argv)
}

// script returns the provisioning script the guest ran for phase.
func (g *fakeStartGuest) script(t *testing.T, phase string) string {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.commands {
		if len(c.Argv) == 3 && c.Argv[0] == "bash" && c.Argv[1] == "-c" {
			if scriptPhases[n] == phase {
				return c.Argv[2]
			}
			n++
		}
	}
	t.Fatalf("no %s script ran", phase)
	return ""
}

type startFixture struct {
	ident  identity.Config
	log    *startCallLog
	ops    *fakeStartOps
	guest  *fakeStartGuest
	runner *startRunner
	req    *hostv1.StartProjectRequest
	events []*hostv1.StartEvent
}

const startTestProject = "proj"

func newStartFixture(t *testing.T) *startFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ident := identity.Prod
	ca := devmca.GuestCertPath(ident)
	require.NoError(t, os.MkdirAll(filepath.Dir(ca), 0o700))
	require.NoError(t, os.WriteFile(ca, []byte("-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----\n"), 0o600))

	log := &startCallLog{}
	cfg := schema.Config{Project: schema.Project{Name: startTestProject}}
	f := &startFixture{
		ident: ident,
		log:   log,
		ops:   &fakeStartOps{log: log, cfg: cfg},
		guest: &fakeStartGuest{log: log},
		req:   &hostv1.StartProjectRequest{Project: startTestProject, MacCwd: t.TempDir(), ProjectIp: "127.42.0.7"},
	}
	f.runner = &startRunner{ops: f.ops, guest: f.guest, ident: ident, fingerprint: "fp-test"}
	return f
}

func (f *startFixture) run(ctx context.Context) *hostv1.StartResult {
	var mu sync.Mutex
	return f.runner.run(ctx, f.req, func(ev *hostv1.StartEvent) {
		mu.Lock()
		defer mu.Unlock()
		f.events = append(f.events, ev)
	})
}

func (f *startFixture) steps() []string {
	var out []string
	for _, ev := range f.events {
		if s := ev.GetStep(); s != nil {
			out = append(out, s.GetLabel())
		}
	}
	return out
}

func (f *startFixture) lines() []string {
	var out []string
	for _, ev := range f.events {
		if l := ev.GetLine(); l != nil {
			out = append(out, l.GetText())
		}
	}
	return out
}

func (f *startFixture) writeBaseline(t *testing.T) {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(f.ident, startTestProject, StateSnapshot{Cfg: f.ops.cfg}))
}

// assertResultLast checks the run returned res and emitted it as its
// last event.
func (f *startFixture) assertResultLast(t *testing.T, res *hostv1.StartResult) {
	t.Helper()
	require.NotEmpty(t, f.events)
	last := f.events[len(f.events)-1].GetResult()
	require.NotNil(t, last, "the result is the last event")
	assert.Same(t, res, last)
}

func TestHostStartColdStartOrder(t *testing.T) {
	f := newStartFixture(t)
	f.ops.warnings = []string{"route web.proj.test is taken"}
	applyingDuringRunUser := false
	f.guest.onScript = func(_ context.Context, phase string, c guestexec.Command) (int, error) {
		if phase == "RunUser" {
			applying, err := ReadApplyingConfig(f.ident, startTestProject)
			require.NoError(t, err)
			applyingDuringRunUser = applying != nil
		}
		_, err := io.WriteString(c.Stdout, phase+" says hi\n")
		return 0, err
	}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Nil(t, res.Stage)
	assert.Nil(t, res.Error)
	f.assertResultLast(t, res)
	assert.Equal(t, []string{
		"vmStatus", "approvedConfig", "startVM", "guest true", "requireIronProxyState", "mountVolumes",
		"RunBundle exec", "beginProvisioning", "repoClone",
		"RunUser exec", "endProvisioning", "RunEnforced exec",
	}, f.log.list())
	assert.Equal(t, []string{"starting up", "starting vm", "waiting for vm ready", "provisioning", "ready"}, f.steps())
	assert.Equal(t, []string{
		"::devm:stage:volumes::", "RunBundle says hi", "::devm:stage:repo-clone::",
		"RunUser says hi", "RunEnforced says hi",
	}, f.lines())
	var warnings []string
	for _, ev := range f.events {
		if w := ev.GetWarning(); w != nil {
			warnings = append(warnings, w.GetText())
		}
	}
	assert.Equal(t, []string{"route web.proj.test is taken"}, warnings)

	assert.True(t, applyingDuringRunUser, "the config being applied is recorded before the guest runs anything")
	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, applying, "the config-being-applied record is cleared once the baseline is written")
	baseline, err := ReadStateSnapshot(f.ident, startTestProject)
	require.NoError(t, err)
	require.NotNil(t, baseline)
	assert.Equal(t, "fp-test", baseline.BundleFingerprint)
	assert.Equal(t, []string{"127.42.0.7"}, f.ops.addresses(), "startVM is given the request's address")
	assert.Equal(t, f.req.MacCwd, baseline.MacCwd)
}

// The stage markers of a start, as the CLI shows them: the volumes are
// mounted before the bundle writes into the guest, then the repos are
// cloned into them, then the user's stages.
func TestProvision_StageOrder(t *testing.T) {
	f := newStartFixture(t)
	f.guest.onScript = func(_ context.Context, phase string, c guestexec.Command) (int, error) {
		marker := map[string]string{"RunBundle": "bundle", "RunUser": "install", "RunEnforced": "services"}[phase]
		_, err := io.WriteString(c.Stdout, "::devm:stage:"+marker+"::\n")
		return 0, err
	}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Equal(t, []string{
		"::devm:stage:volumes::", "::devm:stage:bundle::", "::devm:stage:repo-clone::",
		"::devm:stage:install::", "::devm:stage:services::",
	}, f.lines())
	calls := f.log.list()
	assert.Equal(t, []string{"mountVolumes", "RunBundle exec", "beginProvisioning", "repoClone", "RunUser exec"},
		calls[slices.Index(calls, "mountVolumes"):slices.Index(calls, "RunUser exec")+1])
}

// A volumes stage that fails stops the start before the bundle writes
// into the guest, any repo is cloned or any user stage runs, and names
// the stage.
func TestProvision_VolumesFailureStopsTheStart(t *testing.T) {
	f := newStartFixture(t)
	f.ops.mountErr = errors.New("volumes: mount script exit 1: volume data: disk /dev/vdb is missing")

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	assert.Equal(t, "volumes: mount script exit 1: volume data: disk /dev/vdb is missing", res.GetError(), "the stage is named once")
	calls := f.log.list()
	assert.NotContains(t, calls, "RunBundle exec")
	assert.NotContains(t, calls, "repoClone")
	assert.NotContains(t, calls, "RunUser exec")
}

func TestHostStartAdoptInPlace(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: true, Provisioned: true}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Equal(t, []string{
		"vmStatus", "probe devm.target", "probe dirty", "approvedConfig", "applyIronProxy", "requireIronProxyState",
		"mountVolumes", "RunBundle exec", "beginProvisioning", "repoClone",
		"RunUser exec", "endProvisioning", "RunEnforced exec",
	}, f.log.list())
	assert.Equal(t, []string{"starting up", "adopting running vm", "provisioning", "ready"}, f.steps())
	assert.Equal(t, []string{"127.42.0.7"}, f.ops.addresses(), "applyIronProxy is given the request's address")
}

// The baseline a start writes once provisioning succeeds holds no
// address: only the operator's book persists one.
func TestStateSnapshot_HasNoProjectIP(t *testing.T) {
	f := newStartFixture(t)

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	body, err := os.ReadFile(filepath.Join(StateDir(f.ident), startTestProject+".json"))
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &keys))
	require.Contains(t, keys, "cfg", "the baseline was written")
	assert.NotContains(t, keys, "project_ip")
}

func TestHostStartDirtyVMTornDownThenColdStart(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: true, Provisioned: true}
	f.guest.dirty = true

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	calls := f.log.list()
	assert.Equal(t, []string{
		"vmStatus", "probe devm.target", "probe dirty", "approvedConfig",
		"stopVM(destroy=true)", "deleteVM",
		"startVM", "guest true",
	}, calls[:8])
	assert.Equal(t, []string{"starting up", "recovering (teardown + fresh start)", "starting vm", "waiting for vm ready", "provisioning", "ready"}, f.steps())
}

func TestHostStartNeverProvisionedRecreated(t *testing.T) {
	f := newStartFixture(t)
	f.ops.status = vmState{Present: true, Running: true, Provisioned: false}
	f.guest.targetActive = true // the guest's claim is not believed

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	calls := f.log.list()
	assert.Equal(t, []string{
		"vmStatus", "approvedConfig", "stopVM(destroy=true)", "deleteVM", "startVM", "guest true",
	}, calls[:6])
	assert.Equal(t, []string{"starting up", "recreating (never finished provisioning)", "starting vm", "waiting for vm ready", "provisioning", "ready"}, f.steps())
}

func failRunUser(_ context.Context, phase string, _ guestexec.Command) (int, error) {
	if phase == "RunUser" {
		return 1, nil
	}
	return 0, nil
}

// A failed start is a failure in the daemon's error log, naming the
// project, its stage and its error; a cancelled one is not.
func TestHostStartFailureGoesToTheErrorLog(t *testing.T) {
	errs := captureDaemonErrors(t)
	f := newStartFixture(t)
	f.guest.onScript = failRunUser

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	logged := errs.String()
	assert.Contains(t, logged, "start: "+startTestProject+": START_STATE_FAILED at \"provisioning\"")
	assert.Contains(t, logged, res.GetError())
}

// A rollback step that fails is logged as an error once, in the
// result's line, which carries it.
func TestHostStartRollbackFailureIsLoggedOnce(t *testing.T) {
	errs := captureDaemonErrors(t)
	f := newStartFixture(t)
	f.guest.onScript = failRunUser
	f.ops.deleteErr = errors.New("tart said no")

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	assert.Contains(t, res.GetError(), "tart said no")
	logged := errs.String()
	assert.Equal(t, 1, strings.Count(logged, "goroutine stack:"), logged)
	assert.Contains(t, logged, "START_STATE_FAILED")
	assert.Contains(t, logged, "tart said no")
}

// A cancelled start is not an error, but a cleanup that failed is.
func TestHostStartCancelWhoseCleanupFailedIsAnError(t *testing.T) {
	errs := captureDaemonErrors(t)
	f := newStartFixture(t)
	f.ops.deleteErr = errors.New("tart said no")
	ctx, cancel := context.WithCancel(context.Background())
	f.guest.onScript = func(ctx context.Context, phase string, _ guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		cancel()
		return -1, ctx.Err()
	}

	res := f.run(ctx)

	require.Equal(t, hostv1.StartState_START_STATE_CANCELLED, res.GetState())
	logged := errs.String()
	assert.Equal(t, 1, strings.Count(logged, "goroutine stack:"), logged)
	assert.Contains(t, logged, "START_STATE_CANCELLED")
	assert.Contains(t, logged, "tart said no")
}

func TestHostStartCancelIsNotAnError(t *testing.T) {
	errs := captureDaemonErrors(t)
	f := newStartFixture(t)
	f.ops.statusEntered = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-f.ops.statusEntered
		cancel()
	}()

	res := f.run(ctx)

	require.Equal(t, hostv1.StartState_START_STATE_CANCELLED, res.GetState())
	assert.NotContains(t, errs.String(), "START_STATE_CANCELLED")
}

// A start refused for something the user fixes (here, nothing approved)
// is an INFO record, not an error.
func TestHostStartUserRefusalIsNotAnError(t *testing.T) {
	errs := captureDaemonErrors(t)
	info := captureLog(t)
	f := newStartFixture(t)
	f.ops.approvedErr = &ConflictError{Err: errNotApproved}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	assert.NotContains(t, errs.String(), "START_STATE_FAILED")
	assert.Contains(t, info.String(), "start: "+startTestProject+": START_STATE_FAILED at")
}

func TestHostStartFailureTearsDownFreshVM(t *testing.T) {
	f := newStartFixture(t)
	// A baseline left by a VM that is gone: the failed start's teardown
	// removes it with the VM it creates.
	f.writeBaseline(t)
	f.guest.onScript = failRunUser

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	f.assertResultLast(t, res)
	require.NotNil(t, res.Stage)
	assert.Equal(t, "provisioning", *res.Stage)
	require.NotNil(t, res.Error)
	assert.True(t, strings.HasPrefix(*res.Error, "provision: "), *res.Error)
	calls := f.log.list()
	assert.Equal(t, []string{"RunUser exec", "endProvisioning", "stopVM(destroy=true)", "deleteVM"}, calls[len(calls)-4:])
	baseline, err := ReadStateSnapshot(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, baseline, "the deleted VM's baseline is removed")
	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, applying)
}

func TestHostStartFailurePreservesExistingDisk(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: false, Provisioned: true}
	f.guest.onScript = failRunUser

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	calls := f.log.list()
	assert.Equal(t, []string{"RunUser exec", "endProvisioning", "stopVM(destroy=false)"}, calls[len(calls)-3:])
	assert.NotContains(t, calls, "deleteVM")
	baseline, err := ReadStateSnapshot(f.ident, startTestProject)
	require.NoError(t, err)
	assert.NotNil(t, baseline, "the kept disk keeps its baseline")
}

// A start that fails inside its provisioning window restricts egress
// before anything else in its rollback, so a stop that then fails
// leaves the project restricted, not in passthrough.
func TestHostStartFailureRestrictsEgressBeforeStopping(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: false, Provisioned: true}
	f.ops.stopErr = errors.New("stop failed")
	f.guest.onScript = failRunUser

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	calls := f.log.list()
	assert.Equal(t, []string{"RunUser exec", "endProvisioning", "stopVM(destroy=false)"}, calls[len(calls)-3:])
	assert.True(t, f.ops.liveCtx["endProvisioning"], "egress is restricted on a live context")
}

func TestHostStartPostInstallFailureKeepsVM(t *testing.T) {
	f := newStartFixture(t)
	f.guest.onScript = func(_ context.Context, phase string, c guestexec.Command) (int, error) {
		if phase != "RunEnforced" {
			return 0, nil
		}
		_, err := io.WriteString(c.Stdout, "::devm:stage:services::\n")
		return 1, err
	}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Error)
	assert.True(t, strings.HasPrefix(*res.Error, "provision: "), *res.Error)
	calls := f.log.list()
	assert.Equal(t, "RunEnforced exec", calls[len(calls)-1], "nothing is stopped or deleted")
	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, applying)
	baseline, err := ReadStateSnapshot(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, baseline, "a failed start promotes no baseline")
}

func TestHostStartCancelBeforeVMExists(t *testing.T) {
	f := newStartFixture(t)
	f.ops.statusEntered = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-f.ops.statusEntered
		cancel()
	}()

	res := f.run(ctx)

	require.Equal(t, hostv1.StartState_START_STATE_CANCELLED, res.GetState())
	f.assertResultLast(t, res)
	assert.Equal(t, []string{"vmStatus"}, f.log.list(), "nothing to start and nothing to tear down")
}

func TestHostStartCancelDuringProvisioningRollsBack(t *testing.T) {
	f := newStartFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.guest.onScript = func(ctx context.Context, phase string, _ guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		cancel()
		<-ctx.Done()
		return -1, ctx.Err()
	}

	res := f.run(ctx)

	require.Equal(t, hostv1.StartState_START_STATE_CANCELLED, res.GetState())
	require.NotNil(t, res.Stage)
	assert.Equal(t, "provisioning", *res.Stage)
	calls := f.log.list()
	assert.Equal(t, []string{"RunUser exec", "endProvisioning", "stopVM(destroy=true)", "deleteVM"}, calls[len(calls)-4:])
	for _, call := range []string{"endProvisioning", "stopVM(destroy=true)", "deleteVM"} {
		assert.True(t, f.ops.liveCtx[call], "%s runs with a live context", call)
	}
}

func TestHostStartAlreadyProvisionedIsReady(t *testing.T) {
	f := newStartFixture(t)
	f.ops.cfg.SSH = &[]string{"github.com"}
	f.writeBaseline(t)
	require.NoError(t, WriteApplyingConfig(f.ident, startTestProject, f.ops.cfg))
	f.ops.status = vmState{Present: true, Running: true, Provisioned: true}
	f.guest.targetActive = true
	sock := "/tmp/agent.sock"
	f.req.SshAuthSock = &sock
	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Equal(t, []string{"vmStatus", "probe devm.target", "setSSHAuthSock", "endProvisioning"}, f.log.list())
	assert.Equal(t, []string{"starting up", "ready"}, f.steps())
	require.NotNil(t, f.ops.sock)
	assert.Equal(t, sock, *f.ops.sock)
	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.Nil(t, applying, "a config-being-applied record no start owns is cleared")
}

func TestHostStartInstallStepTimeoutFromRequest(t *testing.T) {
	t.Run("reaches the provisioning script", func(t *testing.T) {
		f := newStartFixture(t)
		f.ops.cfg.Functions = []string{"install"}
		seven := int32(7)
		f.req.InstallStepTimeoutSeconds = &seven

		res := f.run(context.Background())

		require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
		assert.Contains(t, f.guest.script(t, "RunUser"), "timeout 7 ")
	})
	t.Run("a value that is not positive fails the start before anything runs", func(t *testing.T) {
		f := newStartFixture(t)
		zero := int32(0)
		f.req.InstallStepTimeoutSeconds = &zero

		res := f.run(context.Background())

		require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
		require.NotNil(t, res.Error)
		assert.Equal(t, `DEVM_INSTALL_STEP_TIMEOUT_S="0": must be a positive whole number of seconds`, *res.Error)
		assert.Empty(t, f.log.list())
	})
}

func TestHostStartLongGuestLineFailsStart(t *testing.T) {
	f := newStartFixture(t)
	f.guest.onScript = func(_ context.Context, phase string, c guestexec.Command) (int, error) {
		if phase != "RunUser" {
			return 0, nil
		}
		_, err := io.WriteString(c.Stdout, strings.Repeat("a", 1<<20+1)+"\nafter\n")
		return 0, err
	}

	done := make(chan *hostv1.StartResult)
	go func() { done <- f.run(context.Background()) }()
	var res *hostv1.StartResult
	select {
	case res = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the start did not return")
	}

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Error)
	assert.Contains(t, *res.Error, "longer than")
	assert.Contains(t, f.lines(), "after", "output after the long line still arrives")
}

func reservedHostnameCfg(f *startFixture) schema.Config {
	cfg := f.ops.cfg
	cfg.Services = schema.OrderedMapOf(map[string]schema.Service{
		"fileserver": {Port: 9999, Hostname: "files.proj." + f.ident.TLD},
	})
	return cfg
}

// vmChanges are the calls that boot, adopt, stop or delete a VM.
var vmChanges = []string{"startVM", "applyIronProxy", "stopVM(destroy=true)", "stopVM(destroy=false)", "deleteVM"}

// A reserved hostname in the approved config is refused before the start
// changes any VM: a running VM is never adopted, stopped or torn down,
// and none is booted, over a config error.
func TestHostStartReservedHostnameRefusedBeforeAnyVMChange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    vmState
		dirty     bool
		wantCalls []string
	}{
		{"cold", vmState{}, false, []string{"vmStatus", "approvedConfig"}},
		{"never provisioned", vmState{Present: true, Running: true}, false, []string{"vmStatus", "approvedConfig"}},
		{"adopt", vmState{Present: true, Running: true, Provisioned: true}, false, []string{"vmStatus", "probe devm.target", "probe dirty", "approvedConfig"}},
		{"dirty", vmState{Present: true, Running: true, Provisioned: true}, true, []string{"vmStatus", "probe devm.target", "probe dirty", "approvedConfig"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartFixture(t)
			f.writeBaseline(t)
			f.ops.status = tc.status
			f.guest.dirty = tc.dirty
			f.ops.cfg = reservedHostnameCfg(f)

			res := f.run(context.Background())

			require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
			require.NotNil(t, res.Error)
			assert.True(t, strings.HasPrefix(*res.Error, `service "fileserver": hostname "files.proj.`), *res.Error)
			calls := f.log.list()
			assert.Equal(t, tc.wantCalls, calls)
			for _, c := range vmChanges {
				assert.NotContains(t, calls, c)
			}
		})
	}
}

// A warm start checks no approval, as before the start moved into the
// daemon: a running, provisioned VM is ready even when the folder's
// config no longer matches what was approved.
func TestHostStartWarmStartSkipsApprovalCheck(t *testing.T) {
	f := newStartFixture(t)
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: true, Provisioned: true}
	f.guest.targetActive = true
	f.ops.approvedErr = &ConflictError{Err: errApproveRequired}

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_SUCCEEDED, res.GetState(), "error: %s", res.GetError())
	assert.Equal(t, []string{"starting up", "ready"}, f.steps())
	assert.NotContains(t, f.log.list(), "approvedConfig")
}

// A start refused for its approval fails with the text that tells the
// user to run `devm approve`, not the internal error: one wording for
// config files that changed since their approval, another for a project
// with none.
func TestHostStartApprovalRefusalIsTheApproveText(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"changed", &ConflictError{Err: errApproveRequired}, approveRefusalMessage},
		{"never approved", &ConflictError{Err: errNotApproved}, notApprovedMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartFixture(t)
			f.ops.approvedErr = tc.err

			res := f.run(context.Background())

			require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
			assert.Equal(t, tc.want, res.GetError())
		})
	}
}

// A config approved again between the check and the start, now with a
// reserved hostname, is refused after startVM, and the fresh VM rolled
// back.
func TestHostStartReservedHostnameAfterReapprovalRollsBack(t *testing.T) {
	f := newStartFixture(t)
	clean := f.ops.cfg
	f.ops.approved = &clean
	f.ops.cfg = reservedHostnameCfg(f)

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Error)
	assert.Contains(t, *res.Error, `service "fileserver"`)
	calls := f.log.list()
	assert.NotContains(t, calls, "requireIronProxyState", "nothing is provisioned")
	assert.Equal(t, []string{"stopVM(destroy=true)", "deleteVM"}, calls[len(calls)-2:])
}

// transportThenOK fails its first command with a transport error, then
// succeeds, recording every command.
type transportThenOK struct {
	commands []guestexec.Command
}

func (g *transportThenOK) Run(_ context.Context, project string, c guestexec.Command) (int, error) {
	g.commands = append(g.commands, c)
	if len(g.commands) == 1 {
		return -1, &guestexec.TransportError{Project: project, Stderr: "connection refused"}
	}
	return 0, nil
}

func TestHostStartVMStartGuestCommandsUseGuestExec(t *testing.T) {
	t.Run("exec-ready probe", func(t *testing.T) {
		g := &transportThenOK{}
		require.NoError(t, waitVMExecReady(context.Background(), g, startTestProject, 10*time.Second))
		require.Len(t, g.commands, 2)
		for _, c := range g.commands {
			assert.Equal(t, []string{"true"}, c.Argv)
		}
	})
	t.Run("grow root", func(t *testing.T) {
		g := &transportThenOK{commands: []guestexec.Command{{}}} // the next command succeeds
		require.NoError(t, growRootFS(context.Background(), g, startTestProject))
		require.Len(t, g.commands, 2)
		c := g.commands[1]
		assert.Equal(t, []string{"bash", "-s"}, c.Argv)
		require.NotNil(t, c.User)
		assert.Equal(t, "root", *c.User)
		require.NotNil(t, c.Stdin)
		script, err := io.ReadAll(c.Stdin)
		require.NoError(t, err)
		assert.Equal(t, buildGrowRootScript(), string(script))
	})
}

// An adopted VM the user started is left running when the CLI's
// SSH_AUTH_SOCK cannot be published: nothing was provisioned on it yet.
func TestHostStartAdoptSockPublishFailureKeepsVM(t *testing.T) {
	f := newStartFixture(t)
	f.ops.cfg.SSH = &[]string{"github.com"}
	f.writeBaseline(t)
	f.ops.status = vmState{Present: true, Running: true, Provisioned: true}
	sock := "/tmp/agent.sock"
	f.req.SshAuthSock = &sock
	f.ops.sockErr = errors.New("proxy server not configured")

	res := f.run(context.Background())

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Error)
	assert.Equal(t, "publish SSH_AUTH_SOCK: proxy server not configured", *res.Error)
	calls := f.log.list()
	assert.Equal(t, "setSSHAuthSock", calls[len(calls)-1], "nothing is flushed, stopped or deleted")
}

// A start that provisioned the VM but could not write its baseline
// fails with baselineWriteFailed's text and keeps the VM and the
// config-being-applied record.
func TestHostStartBaselineWriteFailureKeepsVM(t *testing.T) {
	f := newStartFixture(t)
	stateDir := StateDir(f.ident)
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })
	f.guest.onScript = func(_ context.Context, phase string, _ guestexec.Command) (int, error) {
		if phase == "RunEnforced" {
			require.NoError(t, os.Chmod(stateDir, 0o500))
		}
		return 0, nil
	}

	res := f.run(context.Background())
	require.NoError(t, os.Chmod(stateDir, 0o700))

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Stage)
	assert.Equal(t, "provisioning", *res.Stage)
	require.NotNil(t, res.Error)
	assert.True(t, strings.HasPrefix(*res.Error, "proj is provisioned and running, but devm could not record the applied config: "), *res.Error)
	assert.Contains(t, *res.Error, "until a start records it, devm treats the VM as never provisioned")
	calls := f.log.list()
	assert.Equal(t, "RunEnforced exec", calls[len(calls)-1], "nothing is flushed, stopped or deleted")
	applying, err := ReadApplyingConfig(f.ident, startTestProject)
	require.NoError(t, err)
	assert.NotNil(t, applying, "the config-being-applied record is kept")
}

// A cancel that lands while an earlier failure is being rolled back does
// not change the outcome: the start failed first.
func TestHostStartCancelDuringRollbackStaysFailed(t *testing.T) {
	f := newStartFixture(t)
	f.guest.onScript = failRunUser
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.ops.onStop = cancel

	res := f.run(ctx)

	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	require.NotNil(t, res.Stage)
	assert.Equal(t, "provisioning", *res.Stage)
	require.NotNil(t, res.Error)
	assert.True(t, strings.HasPrefix(*res.Error, "provision: "), *res.Error)
	assert.Contains(t, f.log.list(), "deleteVM", "the rollback still finishes")
}
