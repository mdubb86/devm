package host

import (
	"context"
	"fmt"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// flushCLIFn builds the mutagen CLI a project's flush
// (ProjectOps.flushProject) runs through; tests substitute a scripted
// one.
var flushCLIFn = func(cfg identity.Config) (*mutagen.CLI, error) {
	bin, err := mutagenEnsureFn(cfg.RuntimeDir())
	if err != nil {
		return nil, fmt.Errorf("mutagen: extract binary: %w", err)
	}
	return NewMutagenCLI(cfg, bin, mutagen.OSExec), nil
}

// FlushProjectPurpose says which of a project's flushes
// ProjectOps.flushProject runs.
type FlushProjectPurpose string

const (
	// FlushForInitialSync is a start's wait for the workspace to be
	// filled before install and startup run (FlushAll): fail-fast.
	FlushForInitialSync FlushProjectPurpose = "initial-sync"
	// FlushBeforeTeardownPurpose is a failed start's flush before its VM
	// goes (FlushBeforeTeardown): best-effort, and nothing to do for a
	// VM tart reports not running.
	FlushBeforeTeardownPurpose FlushProjectPurpose = "before-teardown"
)

// vmRunningForFlush is whether name's VM runs, as tart reports it, for a
// flush that is skipped when the VM is not running (a stop's, a failed
// start's before its teardown). When tart cannot be asked, the failure is
// logged and the flush is tried anyway: a flush of a VM that turns out
// to be gone only fails, while skipping one of a running VM would lose
// what it had not synced. A flush that fails is reported as the
// operation's failure, as any other.
func vmRunningForFlush(ctx context.Context, tr *tart.Tart, route, name string) bool {
	vms, err := tr.List(ctx)
	if err != nil {
		daemonlog.Errorf(ctx, "%s %s: tart list: %v (flushing as if the VM runs)", route, name, err)
		return true
	}
	return vmRunning(vms, name)
}
