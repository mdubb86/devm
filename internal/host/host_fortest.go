package host

import (
	"context"
	"fmt"
	"sync"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/recipes"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
	"github.com/mdubb86/devm/internal/wire"
)

// TestingT is the part of a test ServeTestHost uses; *testing.T has it.
type TestingT interface {
	Helper()
	Cleanup(func())
	Errorf(format string, args ...any)
}

// ServeTestHost serves a host API that answers from ident's state, as
// the daemon's does, until the test ends, and returns its client. The
// host runs no start. Its stops run through the returned
// StopOpsForTest, which touches no VM; it starts with the project's VM
// present and running, and the VM listing status reports is the
// StopOpsForTest's. The guest has no terminal sessions. Its secrets are
// kept in ident's secret store. Purge sees the VMs the StopOpsForTest
// names (VMNames). Its recipes cache is ident's, synced from the
// releases endpoint DEVM_RECIPES_URL names then. Its project locks are
// the StopOpsForTest's Locks. Its attaches read the VM from the
// StopOpsForTest (Running and Provisioned), write the ssh entry through
// it, and find devm.target active. Its passthrough windows and
// approvals take the same project locks. Its proposals know no started
// project's folder, VM status reports the StopOpsForTest's VM, and the
// agent socket it sets reaches no agent bridge. Its snapshot calls read
// and change ident's archives; capture and restore are not wired, since
// they have no VM to reach the guest through. cache is its host's
// status cache: approvals and proposals use it, and StatusAll
// summarizes it, seeing no orphaned VMs. routes is its route table. Its
// Watch reports cache, routes and ironProxyState. A host that cannot be
// served fails t, and its client is nil.
func ServeTestHost(t TestingT, ident identity.Config, cache *StateCache, routes *route.Routes) (hostv1.HostServiceClient, *StopOpsForTest) {
	t.Helper()
	hub := watchStores(cache, routes, ironProxyState)
	t.Cleanup(func() { ironProxyState.setOnChange(nil) })
	locks := NewProjectLocks()
	ops := &StopOpsForTest{Present: true, Running: true, Locks: locks}
	reg := &StartStopRegistry{}
	hc, closeHost, err := Dial(&hostService{
		reg:         reg,
		runner:      &startRunner{ident: ident},
		stopper:     &stopRunner{ops: ops, ident: ident},
		status:      &statusReader{ident: ident, vms: ops, guest: noSessionsGuest{}},
		secrets:     secret.NewFileBackend(ident.SecretsDir()),
		volumes:     &volumeLister{ident: ident, locks: locks},
		purger:      &purger{ident: ident, reg: reg, locks: locks, vms: ops},
		recipes:     newRecipesCache(ident.RecipesCacheDir(), recipes.ReleasesURL()),
		configs:     &projectConfigs{ident: ident, locks: locks},
		attach:      &attacher{ops: ops, guest: noSessionsGuest{}},
		passthrough: &passthroughWindows{ident: ident, locks: locks},
		approvals:   &approvals{ident: ident, cache: cache, locks: locks},
		proposals:   &proposals{ident: ident, cache: cache},
		vms:         ops,
		agentSock:   &ProxyServer{},
		snapshots:   &snapshotCalls{ident: ident},
		statusAll:   &statusAllReader{ident: ident, vms: noVMs{}, cache: cache, starts: reg},
		watch:       hub,
	})
	if err != nil {
		t.Errorf("host test host: %v", err)
		return nil, ops
	}
	t.Cleanup(func() {
		if err := closeHost(); err != nil {
			t.Errorf("host test host: %v", err)
		}
	})
	return hc, ops
}

// StopOpsForTest is a stop's and an attach's project operations for a
// test: it records each call and touches nothing. Its teardown tail
// has the real steps' labels, each recording "step:<label>". Set its
// fields before the stop or attach runs.
type StopOpsForTest struct {
	mu    sync.Mutex
	calls []string
	// Present and Running are what the VM listing answers; ListErr, when
	// set, is its failure. PresentAfterStop, when set, is what it
	// answers once the VM is stopped.
	Present, Running bool
	PresentAfterStop *bool
	// Provisioned is whether a start finished provisioning the VM, as
	// an attach reads it.
	Provisioned bool
	// VMNames are the VMs purge sees.
	VMNames []string
	ListErr error
	stopped bool
	// StopErr fails the plain stop, RoutesErr the route removal.
	StopErr   error
	RoutesErr error
	// SnapErr fails the capture of an entry; StepErr a teardown step.
	SnapErr map[string]error
	StepErr map[string]error
	// OnStep, when set, runs inside each teardown step and the stop.
	OnStep func(label string)
	// OnUnlock, when set, runs as the stop lets the project lock go.
	OnUnlock func()
	// Locks are the project locks the host's volume listing, purge and
	// run take, for a test to hold one.
	Locks *ProjectLocks
}

var (
	_ stopOps   = (*StopOpsForTest)(nil)
	_ attachOps = (*StopOpsForTest)(nil)
)

func (f *StopOpsForTest) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

// Calls lists the calls made so far, in order.
func (f *StopOpsForTest) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *StopOpsForTest) lockProject(string) func() {
	f.record("lock")
	return func() {
		f.record("unlock")
		if f.OnUnlock != nil {
			f.OnUnlock()
		}
	}
}

func (f *StopOpsForTest) destroyProjectSteps() []stopStep {
	var steps []stopStep
	for _, real := range (&ProjectOps{}).destroyProjectSteps() {
		label := real.label
		steps = append(steps, stopStep{label: label, failLater: real.failLater, run: func(context.Context, string) error {
			f.record("step:" + label)
			if label == stopVMLabel {
				f.mu.Lock()
				f.stopped = true
				f.mu.Unlock()
			}
			if f.OnStep != nil {
				f.OnStep(label)
			}
			return f.StepErr[label]
		}})
	}
	return steps
}

func (f *StopOpsForTest) stopVMLocked(_ context.Context, _ string, destroy bool) error {
	f.record(fmt.Sprintf("stopVM(destroy=%v)", destroy))
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	if f.OnStep != nil {
		f.OnStep(stopVMLabel)
	}
	return f.StopErr
}

func (f *StopOpsForTest) removeRoutes(context.Context, string) error {
	f.record("removeRoutes")
	return f.RoutesErr
}

func (f *StopOpsForTest) vmListState(context.Context, string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped && f.PresentAfterStop != nil {
		return *f.PresentAfterStop, false, f.ListErr
	}
	return f.Present, f.Running, f.ListErr
}

func (f *StopOpsForTest) vmStatus(ctx context.Context, name string) (vmState, error) {
	present, running, err := f.vmListState(ctx, name)
	if err != nil {
		return vmState{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return vmState{Present: present, Running: running, Provisioned: f.Provisioned}, nil
}

func (f *StopOpsForTest) vmNames(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.VMNames...), f.ListErr
}

func (f *StopOpsForTest) captureLifecycleSnapshot(_ context.Context, _ string, _ schema.Config, entry string, source wire.SnapshotSource) error {
	f.record(fmt.Sprintf("snapshot:%s:%s", entry, source))
	return f.SnapErr[entry]
}

// noVMs is a tart that lists no VMs.
type noVMs struct{}

func (noVMs) List(context.Context) ([]tart.VM, error) { return nil, nil }

// noSessionsGuest is a guest with no terminal sessions whose
// devm.target is active: every command succeeds and prints nothing.
type noSessionsGuest struct{}

func (noSessionsGuest) Run(context.Context, string, guestexec.Command) (int, error) { return 0, nil }
