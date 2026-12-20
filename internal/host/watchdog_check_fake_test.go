package host

import (
	"context"
	"errors"
	"sync"

	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/wire"
)

// fakeGroundTruth is a shared test fake all watchdog_check_*_test.go
// files use. Only the methods a given test needs get set; the rest
// panic so a test accidentally invoking an unset dependency fails
// loudly.
type fakeGroundTruth struct {
	mu sync.Mutex

	IronProxyHealthFn func(ctx context.Context, projectID string) wire.ProxyHealth
	RespawnIronFn     func(ctx context.Context, projectID string) (bool, error)
	locks             *ProjectLocks

	MutagenPIDFn     func(dataDir string) (int, error)
	RespawnMutagenFn func(ctx context.Context) error
	DataDir          string
	Projects         []string

	TartListFn func(ctx context.Context) ([]tart.VM, error)

	ApproveStateFn func(projectID, macCwd string) (ApproveStateSummary, error)

	ProxyListenerHealthFn   func(ctx context.Context, projectID string) bool
	RespawnProxyListenersFn func(ctx context.Context, projectID string) error

	MutagenSessionsFn         func(ctx context.Context, selector string) ([]mutagen.SyncSession, error)
	PauseMutagenSessionFn     func(ctx context.Context, id string) error
	TerminateMutagenSessionFn func(ctx context.Context, id string) error
	AppliedSessionEntitiesFn  func(projectID string) ([]string, error)
	StartInFlightFn           func(projectID string) bool
	VMRestartsOnExitFn        func(projectID string) bool
}

func (f *fakeGroundTruth) IronProxyHealth(ctx context.Context, projectID string) wire.ProxyHealth {
	if f.IronProxyHealthFn == nil {
		panic("fake: IronProxyHealthFn not set")
	}
	return f.IronProxyHealthFn(ctx, projectID)
}

func (f *fakeGroundTruth) RespawnIronProxy(ctx context.Context, projectID string) (bool, error) {
	if f.RespawnIronFn == nil {
		return false, errors.New("fake: RespawnIronFn not set")
	}
	return f.RespawnIronFn(ctx, projectID)
}

func (f *fakeGroundTruth) projectLocks() *ProjectLocks {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locks == nil {
		f.locks = NewProjectLocks()
	}
	return f.locks
}

func (f *fakeGroundTruth) LockProject(projectID string) func() {
	return f.projectLocks().Lock(projectID)
}

func (f *fakeGroundTruth) TryLockProject(projectID string) (func(), bool) {
	return f.projectLocks().TryLock(projectID)
}

func (f *fakeGroundTruth) MutagenLockPID(dataDir string) (int, error) {
	if f.MutagenPIDFn == nil {
		panic("fake: MutagenPIDFn not set")
	}
	return f.MutagenPIDFn(dataDir)
}

func (f *fakeGroundTruth) RespawnMutagenDaemon(ctx context.Context) error {
	if f.RespawnMutagenFn == nil {
		return errors.New("fake: RespawnMutagenFn not set")
	}
	return f.RespawnMutagenFn(ctx)
}

func (f *fakeGroundTruth) MutagenDataDir() string { return f.DataDir }

func (f *fakeGroundTruth) KnownProjectNames() []string { return f.Projects }

func (f *fakeGroundTruth) TartList(ctx context.Context) ([]tart.VM, error) {
	if f.TartListFn == nil {
		panic("fake: TartListFn not set")
	}
	return f.TartListFn(ctx)
}

func (f *fakeGroundTruth) ApproveState(projectID, macCwd string) (ApproveStateSummary, error) {
	if f.ApproveStateFn == nil {
		panic("fake: ApproveStateFn not set")
	}
	return f.ApproveStateFn(projectID, macCwd)
}

func (f *fakeGroundTruth) ProxyListenerHealth(ctx context.Context, projectID string) bool {
	if f.ProxyListenerHealthFn == nil {
		panic("fake: ProxyListenerHealthFn not set")
	}
	return f.ProxyListenerHealthFn(ctx, projectID)
}

func (f *fakeGroundTruth) RespawnProxyListeners(ctx context.Context, projectID string) error {
	if f.RespawnProxyListenersFn == nil {
		return errors.New("fake: RespawnProxyListenersFn not set")
	}
	return f.RespawnProxyListenersFn(ctx, projectID)
}

func (f *fakeGroundTruth) MutagenSessions(ctx context.Context, selector string) ([]mutagen.SyncSession, error) {
	if f.MutagenSessionsFn == nil {
		panic("fake: MutagenSessionsFn not set")
	}
	return f.MutagenSessionsFn(ctx, selector)
}

func (f *fakeGroundTruth) PauseMutagenSession(ctx context.Context, id string) error {
	if f.PauseMutagenSessionFn == nil {
		panic("fake: PauseMutagenSessionFn not set")
	}
	return f.PauseMutagenSessionFn(ctx, id)
}

func (f *fakeGroundTruth) TerminateMutagenSession(ctx context.Context, id string) error {
	if f.TerminateMutagenSessionFn == nil {
		panic("fake: TerminateMutagenSessionFn not set")
	}
	return f.TerminateMutagenSessionFn(ctx, id)
}

func (f *fakeGroundTruth) StartInFlight(projectID string) bool {
	if f.StartInFlightFn == nil {
		panic("fake: StartInFlightFn not set")
	}
	return f.StartInFlightFn(projectID)
}

func (f *fakeGroundTruth) AppliedSessionEntities(projectID string) ([]string, error) {
	if f.AppliedSessionEntitiesFn == nil {
		panic("fake: AppliedSessionEntitiesFn not set")
	}
	return f.AppliedSessionEntitiesFn(projectID)
}

func (f *fakeGroundTruth) VMRestartsOnExit(projectID string) bool {
	if f.VMRestartsOnExitFn == nil {
		panic("fake: VMRestartsOnExitFn not set")
	}
	return f.VMRestartsOnExitFn(projectID)
}

var _ GroundTruth = (*fakeGroundTruth)(nil)
