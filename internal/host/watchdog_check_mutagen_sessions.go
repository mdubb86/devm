package host

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// mutagenSessionsCheck reconciles devm's mutagen sessions against
// `tart list`. Nothing else ends or pauses a session whose VM devm did
// not stop or delete itself: a VM deleted outside `devm teardown`, a VM
// that stopped after a daemon restart left it unsupervised, a host
// reboot. Nor does anything end the session of a volume or repo dropped
// from devm.yaml. Each pass, per project (by the sessions' project
// label, or by their guest for sessions an earlier devm made without
// labels):
//   - no VM: end its sessions;
//   - VM stopped: pause its unpaused sessions, without a flush (a flush
//     fails on a session that cannot reach its guest), unless the
//     supervisor runs the VM again on its own (a crash, a bare `tart
//     stop`): nothing would resume a session paused meanwhile;
//   - VM running: nothing; resuming is a start's job;
//   - a labelled session whose entity is not in the project's applied
//     entities (AppliedSessionEntities), the config session aside: end
//     it, unless the supervisor is bringing the VM back.
//
// A project a start is provisioning is left alone: the start is setting
// its sessions up, and its baseline, which names its entities, is
// written only when the start finishes.
//
// Projects are acted on one at a time, each under its lock, taken
// without waiting: a busy project (a start, stop, reconcile or guest
// request in flight) is skipped this pass. Under the lock the VMs, the
// supervisor's hold on the VM, the project's sessions and its applied
// entities are read again, so what it acts on is what holds then.
type mutagenSessionsCheck struct{}

func NewMutagenSessionsCheck() Check { return &mutagenSessionsCheck{} }

func (mutagenSessionsCheck) Name() string { return "mutagen-sessions" }

// vmPresence is what `tart list` says of a project's VM.
type vmPresence int

const (
	vmGone vmPresence = iota
	vmIsStopped
	vmIsRunning
)

func vmPresenceOf(vms []tart.VM, project string) vmPresence {
	for _, vm := range vms {
		if vm.Name != project {
			continue
		}
		if vm.Running {
			return vmIsRunning
		}
		return vmIsStopped
	}
	return vmGone
}

// sessionAction is one change the check makes to one session.
type sessionAction struct {
	session mutagen.SyncSession
	verb    string // "pause" or "terminate"
	reason  string
}

// sessionPlan is what one project's sessions need, and the sessions
// devm did not make the way it makes them (a project label but no
// entity label), which it reports rather than acts on.
type sessionPlan struct {
	actions  []sessionAction
	noEntity []mutagen.SyncSession
}

// planSessions decides the actions for one project's sessions. entities
// is the project's applied entities; haveEntities false (the daemon
// could not read them) skips the dropped-entity step, which an unlabeled
// session skips too. restarts says the supervisor runs a stopped VM
// again on its own, so its sessions are left as they are.
func planSessions(sessions []mutagen.SyncSession, vm vmPresence, restarts bool, entities []string, haveEntities bool) sessionPlan {
	var plan sessionPlan
	if vm == vmIsStopped && restarts {
		return plan
	}
	for _, s := range sessions {
		if vm == vmGone {
			plan.actions = append(plan.actions, sessionAction{s, "terminate", "the project has no VM"})
			continue
		}
		// An earlier devm's session carries no labels, so only the VM
		// rules apply to it.
		_, labelled := s.Project()
		entity := s.Entity()
		switch {
		case labelled && entity == "":
			plan.noEntity = append(plan.noEntity, s)
		case labelled && haveEntities && entity != syncname.ConfigSyncLabel && !slices.Contains(entities, entity):
			plan.actions = append(plan.actions, sessionAction{s, "terminate", fmt.Sprintf("entity %q is not in the project's applied config", entity)})
			continue
		}
		if vm == vmIsStopped && !s.Paused {
			plan.actions = append(plan.actions, sessionAction{s, "pause", "the project's VM is stopped"})
		}
	}
	return plan
}

// groupSessions buckets sessions by project: by their project label,
// or, for a session with none, by its guest (mutagen.UnlabeledSessions),
// when that is a devm project's guest. Any other session is no
// project's.
func groupSessions(all []mutagen.SyncSession) map[string][]mutagen.SyncSession {
	out := map[string][]mutagen.SyncSession{}
	for _, s := range all {
		if p, ok := s.Project(); ok {
			out[p] = append(out[p], s)
			continue
		}
		p := guesthost.Project(s.BetaHost)
		if p != "" && guesthost.For(p) == s.BetaHost {
			out[p] = append(out[p], s)
		}
	}
	return out
}

func (mutagenSessionsCheck) Run(ctx context.Context, cache *StateCache, gt GroundTruth) (bool, error) {
	if cache.Global().MutagenDaemonPID == 0 {
		daemonlog.Infof(ctx, "watchdog: mutagen sessions: the mutagen daemon is down; skipping this pass")
		return false, nil
	}
	all, err := gt.MutagenSessions(ctx, "")
	if err != nil {
		return false, fmt.Errorf("mutagen sessions check: list sessions: %w", err)
	}
	byProject := groupSessions(all)
	if len(byProject) == 0 {
		return false, nil
	}
	vms, err := gt.TartList(ctx)
	if err != nil {
		return false, fmt.Errorf("mutagen sessions check: tart list: %w; skipping this pass", err)
	}

	projects := make([]string, 0, len(byProject))
	for p := range byProject {
		projects = append(projects, p)
	}
	sort.Strings(projects)

	drifted := false
	for _, p := range projects {
		ctx := daemonlog.WithProject(ctx, p)
		if gt.StartInFlight(p) {
			continue
		}
		entities, err := gt.AppliedSessionEntities(p)
		if err != nil {
			daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: cannot read its applied config, so no session is ended for an entity it dropped: %v", p, err)
		}
		plan := planSessions(byProject[p], vmPresenceOf(vms, p), gt.VMRestartsOnExit(p), entities, err == nil)
		for _, s := range plan.noEntity {
			daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: session %s (%s) carries no %s label; devm makes no such session, so it is left alone",
				p, s.Name, s.ID, mutagen.EntityLabel)
		}
		if len(plan.actions) == 0 {
			continue
		}
		if reconcileProjectSessions(ctx, gt, p, err == nil) {
			drifted = true
		}
	}
	return drifted, nil
}

// reconcileProjectSessions takes project's lock without waiting, reads
// the VMs, the supervisor's hold on the VM, the project's sessions and
// its applied entities again, and makes the changes they need now,
// then releases the lock. Every change is logged, and every failure
// logged as an error. It reports whether it changed a session.
func reconcileProjectSessions(ctx context.Context, gt GroundTruth, project string, entitiesWereRead bool) bool {
	unlock, ok := gt.TryLockProject(project)
	if !ok {
		daemonlog.Infof(ctx, "watchdog: mutagen sessions: project %s is busy; skipping it this pass", project)
		return false
	}
	defer unlock()
	if gt.StartInFlight(project) {
		return false
	}

	vms, err := gt.TartList(ctx)
	if err != nil {
		daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: tart list under its lock: %v; skipping it this pass", project, err)
		return false
	}
	labelled, err := gt.MutagenSessions(ctx, mutagen.ProjectSelector(project))
	if err != nil {
		daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: list sessions under its lock: %v", project, err)
		return false
	}
	all, err := gt.MutagenSessions(ctx, "")
	if err != nil {
		daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: list sessions under its lock: %v", project, err)
		return false
	}
	sessions := append(labelled, mutagen.UnlabeledSessions(all, project)...)
	entities, err := gt.AppliedSessionEntities(project)
	if err != nil && entitiesWereRead {
		daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project %s: cannot read its applied config, so no session is ended for an entity it dropped: %v", project, err)
	}
	plan := planSessions(sessions, vmPresenceOf(vms, project), gt.VMRestartsOnExit(project), entities, err == nil)

	drifted := false
	for _, a := range plan.actions {
		var actErr error
		switch a.verb {
		case "pause":
			actErr = gt.PauseMutagenSession(ctx, a.session.ID)
		case "terminate":
			actErr = gt.TerminateMutagenSession(ctx, a.session.ID)
		}
		if actErr != nil {
			daemonlog.Errorf(ctx, "watchdog: mutagen sessions: project=%s session=%s action=%s reason=%s: failed: %v",
				project, a.session.Name, a.verb, a.reason, actErr)
			continue
		}
		drifted = true
		daemonlog.Infof(ctx, "watchdog: mutagen sessions: project=%s session=%s action=%s reason=%s", project, a.session.Name, a.verb, a.reason)
	}
	return drifted
}
