package host

import (
	"context"
	"fmt"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
)

type vmCheck struct{}

func NewVMCheck() Check { return &vmCheck{} }

func (vmCheck) Name() string { return "vm" }

func (vmCheck) Run(ctx context.Context, cache *StateCache, gt GroundTruth) (bool, error) {
	// Read expected before `tart list`: a startVM or stopVM that
	// writes VMState while the list is in flight leaves the list stale,
	// and the compare-and-set below lets that newer write win. It cannot
	// see a stop and a start that both finish during the list (the value
	// returns to what was read); the stale observation then stands until
	// the next pass corrects it.
	projects := gt.KnownProjectNames()
	expected := make(map[string]VMState, len(projects))
	for _, projectID := range projects {
		if row, ok := cache.ProjectRow(projectID); ok {
			expected[projectID] = row.VMState
		}
	}

	vms, err := gt.TartList(ctx)
	if err != nil {
		return false, fmt.Errorf("vm check: tart list: %w", err)
	}
	observed := make(map[string]VMState, len(vms))
	for _, vm := range vms {
		if vm.Running {
			observed[vm.Name] = VMRunning
		} else {
			observed[vm.Name] = VMStopped
		}
	}
	driftedAny := false
	for _, projectID := range projects {
		ctx := daemonlog.WithProject(ctx, projectID)
		want, ok := expected[projectID]
		if !ok {
			continue
		}
		obs, present := observed[projectID]
		if !present {
			obs = VMAbsent
		}
		if obs == want {
			cache.TouchProjectReconciled(projectID)
			continue
		}
		applied := false
		cache.UpdateProject(projectID, func(row *ProjectRow) {
			if row.VMState != want {
				return
			}
			row.VMState = obs
			row.LastReconciledAt = time.Now()
			applied = true
		})
		if applied {
			driftedAny = true
			daemonlog.Warnf(ctx, "watchdog: drift on vm for %s: %s → %s, cache reconciled to observed",
				projectID, want, obs)
		} else {
			daemonlog.Infof(ctx, "watchdog: vm for %s changed during tart list; observed %s not recorded", projectID, obs)
		}
	}
	return driftedAny, nil
}
