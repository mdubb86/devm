package host

import (
	"context"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
)

type approveCheck struct{}

func NewApproveCheck() Check { return &approveCheck{} }

func (approveCheck) Name() string { return "approve-state" }

func (approveCheck) Run(ctx context.Context, cache *StateCache, gt GroundTruth) (bool, error) {
	driftedAny := false
	for _, projectID := range gt.KnownProjectNames() {
		ctx := daemonlog.WithProject(ctx, projectID)
		expected, _ := cache.ProjectRow(projectID)
		if expected.MacCwd == "" {
			// MacCwd is only set once startVM has run for this project;
			// its absence signals "not started yet" — skip the check.
			continue
		}

		newSummary, err := gt.ApproveState(projectID, expected.MacCwd)
		if err != nil {
			daemonlog.Errorf(ctx, "watchdog: approve check: observe approve state for %s: %v", projectID, err)
			cache.TouchProjectReconciled(projectID)
			continue
		}

		if approveStateEqual(expected.ApproveState, newSummary) {
			cache.TouchProjectReconciled(projectID)
			continue
		}

		driftedAny = true
		daemonlog.Warnf(ctx, "watchdog: drift on approve-state for %s: diverged %v → %v, cache reconciled to observed",
			projectID, expected.ApproveState.Diverged, newSummary.Diverged)
		cache.UpdateProject(projectID, func(row *ProjectRow) {
			row.ApproveState = newSummary
			row.LastReconciledAt = time.Now()
		})
	}
	return driftedAny, nil
}

func approveStateEqual(a, b ApproveStateSummary) bool {
	return a.Diverged == b.Diverged && timeEq(a.ApprovedSince, b.ApprovedSince)
}

func timeEq(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}
