package mutagen

import (
	"context"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
)

// Every session devm creates carries two labels: ProjectLabel, the
// project's name, and EntityLabel, the repo or volume label it syncs, or
// syncname.ConfigSyncLabel for the config session. devm finds a project's
// sessions by these labels, never by session name: names join the
// project and label with "-", and both may contain "-".
const (
	ProjectLabel = "devm-project"
	EntityLabel  = "devm-entity"
)

// ProjectSelector selects every session of project.
func ProjectSelector(project string) string {
	return ProjectLabel + "=" + project
}

// EntitySelector selects project's session for entity.
func EntitySelector(project, entity string) string {
	return ProjectSelector(project) + "," + EntityLabel + "=" + entity
}

// Project returns the project s belongs to, and whether s carries a
// project label at all.
func (s SyncSession) Project() (string, bool) {
	p, ok := s.Labels[ProjectLabel]
	return p, ok
}

// Entity returns the entity s syncs, or "" when it carries no entity
// label.
func (s SyncSession) Entity() string {
	return s.Labels[EntityLabel]
}

// UnlabeledSessions returns the sessions that sync with project's guest
// but carry no project label: sessions an earlier devm made, before
// sessions were labelled, whatever their names. Each one is retired
// (RetireUnlabeled) the next time devm sets the project's sessions up,
// and created again with labels.
func UnlabeledSessions(sessions []SyncSession, project string) []SyncSession {
	var out []SyncSession
	for _, s := range sessions {
		if _, labelled := s.Project(); labelled || s.BetaHost != guesthost.For(project) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// UnlabeledEntity returns the entity an unlabeled session of project
// syncs, read from the name devm gave it: SessionName(project, entity),
// or devm-config-<project>, the config session of before its rename.
// It returns "" for a name devm does not make.
func UnlabeledEntity(s SyncSession, project string) string {
	if s.Name == "devm-config-"+project {
		return syncname.ConfigSyncLabel
	}
	prefix := SessionName(project, "")
	if strings.HasPrefix(s.Name, prefix) && len(s.Name) > len(prefix) {
		return strings.TrimPrefix(s.Name, prefix)
	}
	return ""
}

// RetireUnlabeled ends an unlabeled session without losing what it has
// not synced yet: it flushes the session (Flush), then terminates it. A
// paused one whose entity is still configured is flushed too, which
// resumes it, as a warm start resumes a paused session: the resume keeps
// its sync history, so a change made on either side while it was paused
// crosses before it ends. A paused one whose entity is no longer configured is
// terminated as it is: resuming it could carry its guest-side deletions
// into the Mac mirror of a path devm no longer syncs. A failure leaves
// the session in place, as an *UnlabeledSessionError.
func (c *CLI) RetireUnlabeled(ctx context.Context, s SyncSession, configured bool) error {
	if !s.Paused || configured {
		// Flush's resume is what resumes a paused configured session.
		s.Paused = false
		if err := c.Flush(ctx, s); err != nil {
			return &UnlabeledSessionError{Name: s.Name, Step: "flush", Err: err}
		}
	}
	if err := c.SyncTerminate(ctx, s.ID); err != nil {
		return &UnlabeledSessionError{Name: s.Name, Step: "terminate", Err: err}
	}
	return nil
}

// UnlabeledSessionError is a session an earlier devm made that could
// not be retired; it was left in place.
type UnlabeledSessionError struct {
	Name string
	Step string
	Err  error
}

func (e *UnlabeledSessionError) Error() string {
	return fmt.Sprintf("mutagen session %s was made by an earlier devm and carries no labels, so devm replaces it; "+
		"the %s failed, so it was left in place: %v", e.Name, e.Step, e.Err)
}

func (e *UnlabeledSessionError) Unwrap() error { return e.Err }

// FindSession returns project's session for entity, or nil when there
// is none. devm creates one session per project and entity, so more
// than one is an error naming each.
func (c *CLI) FindSession(ctx context.Context, project, entity string) (*SyncSession, error) {
	sessions, err := c.SyncList(ctx, EntitySelector(project, entity))
	if err != nil {
		return nil, err
	}
	switch len(sessions) {
	case 0:
		return nil, nil
	case 1:
		return &sessions[0], nil
	}
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.ID
	}
	return nil, fmt.Errorf("project %q has %d sessions for %q (%s); devm makes one: end the extra ones",
		project, len(sessions), entity, strings.Join(ids, ", "))
}
