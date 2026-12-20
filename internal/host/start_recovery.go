package host

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// daemonRestarted is the error a start cut off by the daemon dying is
// recorded with.
const daemonRestarted = "daemon restarted"

// recoverInterruptedStarts cleans up every start the daemon died in the
// middle of — a last-start record still "running" at boot, when no start
// can be running — with runner's failed-start rollback, records it as
// failed with "daemon restarted", and returns the projects it cleaned
// up. A project with a baseline keeps its disk, stopped; one without is
// torn down. A project whose cleanup failed is recorded the same way
// but not returned: its VM may still be running. One project's failure
// does not stop the others; it is logged.
func recoverInterruptedStarts(ctx context.Context, runner *startRunner) ([]string, error) {
	projects, err := lastStartProjects(runner.ident)
	if err != nil {
		return nil, fmt.Errorf("start recovery: %w", err)
	}
	var recovered []string
	for _, project := range projects {
		pctx := daemonlog.WithProject(ctx, project)
		ls, err := ReadLastStart(runner.ident, project)
		if err != nil {
			daemonlog.Errorf(pctx, "start recovery: %s: %v", project, err)
			continue
		}
		if ls == nil || ls.State != "running" {
			continue
		}
		if recoverInterruptedStart(pctx, runner, project, *ls) {
			recovered = append(recovered, project)
		}
	}
	return recovered, nil
}

// recoverInterruptedStart cleans up and records one interrupted start,
// and reports whether the cleanup succeeded.
func recoverInterruptedStart(ctx context.Context, runner *startRunner, project string, ls wire.LastStart) bool {
	// A baseline that cannot be read keeps the disk, as a start does:
	// it is never a reason to delete the VM.
	preserve := true
	baseline, err := ReadStateSnapshot(runner.ident, project)
	if err != nil {
		daemonlog.Errorf(ctx, "start recovery: %s: read the baseline: %v; keeping the disk", project, err)
	} else {
		preserve = baseline != nil
	}
	daemonlog.Infof(ctx, "start recovery: %s: the daemon restarted during a start at %q; cleaning up (keep disk: %v)", project, stageText(ls.Stage), preserve)

	r := &startRun{startRunner: runner, name: project, emit: func(*hostv1.StartEvent) {}}
	cleaned := true
	if err := r.rollback(ctx, preserve); err != nil {
		daemonlog.Errorf(ctx, "start recovery: %s: cleanup incomplete: %v", project, err)
		cleaned = false
	}

	finishedAt := time.Now().UTC()
	msg := daemonRestarted
	ls.State = "failed"
	ls.Error = &msg
	ls.FinishedAt = &finishedAt
	if err := WriteLastStart(runner.ident, project, ls); err != nil {
		daemonlog.Errorf(ctx, "start recovery: %s: record the start as failed: %v", project, err)
	}
	return cleaned
}

// projectsToRebind lists the adopted projects whose listeners boot binds
// again: not one whose interrupted start was just cleaned up, whose IP
// that cleanup released.
func projectsToRebind(adopted, recovered []string) []string {
	var out []string
	for _, id := range adopted {
		if !slices.Contains(recovered, id) {
			out = append(out, id)
		}
	}
	return out
}

func stageText(stage *string) string {
	if stage == nil {
		return ""
	}
	return *stage
}
