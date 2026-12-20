package mutagen

import (
	"context"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectors(t *testing.T) {
	assert.Equal(t, "devm-project=web-api", ProjectSelector("web-api"))
	assert.Equal(t, "devm-project=web-api,devm-entity=config-sync", EntitySelector("web-api", syncname.ConfigSyncLabel))
}

func TestSyncSession_ProjectAndEntity(t *testing.T) {
	s := SyncSession{Labels: map[string]string{ProjectLabel: "p", EntityLabel: "e"}}
	p, ok := s.Project()
	assert.True(t, ok)
	assert.Equal(t, "p", p)
	assert.Equal(t, "e", s.Entity())

	_, ok = SyncSession{}.Project()
	assert.False(t, ok, "a session with no labels has no project")
}

// A session counts as an earlier devm's, carrying no labels, by its
// guest alone: whatever its name, so the config session of before the
// rename (devm-config-<p>) counts too. Another project's session and a
// labelled one do not.
func TestUnlabeledSessions(t *testing.T) {
	sessions := []SyncSession{
		{ID: "legacy-config", Name: "devm-config-web", BetaHost: "devm-web"},
		{ID: "vol", Name: "devm-web-data", BetaHost: "devm-web"},
		{ID: "labelled", Name: "devm-web-repo", BetaHost: "devm-web", Labels: map[string]string{ProjectLabel: "web"}},
		{ID: "other", Name: "devm-web-api-repo", BetaHost: "devm-web-api"},
		{ID: "local", Name: "devm-web-x"},
	}
	var ids []string
	for _, s := range UnlabeledSessions(sessions, "web") {
		ids = append(ids, s.ID)
	}
	assert.Equal(t, []string{"legacy-config", "vol"}, ids)
}

// statusKey is the `sync list` that reads session id's status.
func statusKey(id string) string {
	return "/bin/mutagen sync list --template {{json .}} " + id
}

func statusRow(id, status string) fakeResult {
	return fakeResult{stdout: `[{"identifier":"` + id + `","status":"` + status + `"}]`}
}

// An unlabeled session is resumed before its flush, paused or not: an
// unpaused one may be waiting out mutagen's reconnect interval (its
// guest was down when mutagen last tried), and mutagen refuses to flush
// it until it reconnects. The resume reconnects it now. The flush waits
// until mutagen reports the session synchronizing.
func TestRetireUnlabeled_ResumesWaitsThenFlushesAndTerminates(t *testing.T) {
	for _, s := range []SyncSession{
		{ID: "s1", Name: "devm-config-web"},
		{ID: "s1", Name: "devm-web-data", Paused: true},
	} {
		fake := newFakeExec()
		fake.results[statusKey("s1")] = []fakeResult{statusRow("s1", "connecting-beta"), statusRow("s1", "scanning")}
		cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
		require.NoError(t, cli.RetireUnlabeled(context.Background(), s, true))
		assert.Equal(t, [][]string{{"sync", "resume", "s1"}, {"sync", "flush", "s1"}, {"sync", "terminate", "s1"}}, controlCalls(fake), "paused=%v", s.Paused)
		assert.Empty(t, fake.results[statusKey("s1")], "the flush waited until the session was synchronizing (paused=%v)", s.Paused)
	}
}

// An unpaused session whose entity is no longer configured syncs
// already; it is reconnected and flushed like a configured one.
func TestRetireUnlabeled_FlushesAnUnpausedRemovedSession(t *testing.T) {
	fake := newFakeExec()
	fake.results[statusKey("s1")] = []fakeResult{statusRow("s1", "watching")}
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	require.NoError(t, cli.RetireUnlabeled(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data"}, false))
	assert.Equal(t, [][]string{{"sync", "resume", "s1"}, {"sync", "flush", "s1"}, {"sync", "terminate", "s1"}}, controlCalls(fake))
}

// A paused session whose entity is no longer configured is ended as it
// is: a resume could push changes for a path devm no longer syncs.
func TestRetireUnlabeled_EndsAPausedRemovedSessionWithoutAResume(t *testing.T) {
	fake := newFakeExec()
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	require.NoError(t, cli.RetireUnlabeled(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data", Paused: true}, false))
	assert.Equal(t, [][]string{{"sync", "terminate", "s1"}}, controlCalls(fake))
}

// A session that does not reach synchronizing within the bound is left
// in place, unflushed, with an error naming the status it was last in.
func TestRetireUnlabeled_SessionThatNeverSynchronizesIsLeft(t *testing.T) {
	fake := newFakeExec()
	fake.stdout[statusKey("s1")] = `[{"identifier":"s1","status":"connecting-beta"}]`
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run, SynchronizingTimeout: 600 * time.Millisecond}
	err := cli.RetireUnlabeled(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data"}, true)
	var ue *UnlabeledSessionError
	require.ErrorAs(t, err, &ue)
	var ne *NotSynchronizingError
	require.ErrorAs(t, err, &ne)
	assert.Equal(t, "connecting-beta", ne.Status)
	assert.Contains(t, err.Error(), "left in place")
	assert.Equal(t, [][]string{{"sync", "resume", "s1"}}, controlCalls(fake))
}

// A halted session never synchronizes on its own: the wait fails at
// once rather than at the timeout. A disconnected one, waiting out
// mutagen's reconnect interval, is still waited for.
func TestAwaitSynchronizing_HaltedSessionFailsAtOnce(t *testing.T) {
	for _, status := range []string{"halted-on-root-emptied", "halted-on-root-deletion", "halted-on-root-type-change"} {
		fake := newFakeExec()
		fake.stdout[statusKey("s1")] = `[{"identifier":"s1","status":"` + status + `"}]`
		cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run, SynchronizingTimeout: time.Minute}
		start := time.Now()
		err := cli.awaitSynchronizing(context.Background(), "s1")
		var he *SessionHaltedError
		require.ErrorAs(t, err, &he, status)
		assert.Equal(t, status, he.Status)
		assert.Less(t, time.Since(start), 5*time.Second, "%s did not fail at once", status)
	}
	fake := newFakeExec()
	fake.results[statusKey("s1")] = []fakeResult{statusRow("s1", "disconnected"), statusRow("s1", "watching")}
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	require.NoError(t, cli.awaitSynchronizing(context.Background(), "s1"))
}

// Flush refuses a paused session without touching it: resuming one is
// the caller's decision.
func TestFlush_RefusesAPausedSession(t *testing.T) {
	fake := newFakeExec()
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	err := cli.Flush(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data", Paused: true})
	var pe *SessionPausedError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "devm-web-data", pe.Name)
	assert.Empty(t, fake.calls, "no resume, no status read, no flush")
}

// A status mutagen does not define stops the wait at once.
func TestRetireUnlabeled_UnknownStatusFails(t *testing.T) {
	fake := newFakeExec()
	fake.stdout[statusKey("s1")] = `[{"identifier":"s1","status":"bogus"}]`
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	err := cli.RetireUnlabeled(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data"}, true)
	var ue *UnlabeledSessionError
	require.ErrorAs(t, err, &ue)
	assert.Contains(t, err.Error(), "bogus")
	assert.Equal(t, [][]string{{"sync", "resume", "s1"}}, controlCalls(fake))
}

func TestRetireUnlabeled_FailedFlushLeavesTheSession(t *testing.T) {
	fake := newFakeExec()
	fake.stdout[statusKey("s1")] = `[{"identifier":"s1","status":"watching"}]`
	fake.exit["/bin/mutagen sync flush s1"] = 1
	fake.stderr["/bin/mutagen sync flush s1"] = "boom"
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	err := cli.RetireUnlabeled(context.Background(), SyncSession{ID: "s1", Name: "devm-web-data", Paused: true}, true)
	var ue *UnlabeledSessionError
	require.ErrorAs(t, err, &ue)
	assert.Equal(t, "devm-web-data", ue.Name)
	assert.Contains(t, err.Error(), "boom")
	assert.Contains(t, err.Error(), "left in place")
	assert.Equal(t, [][]string{{"sync", "resume", "s1"}, {"sync", "flush", "s1"}}, controlCalls(fake))
}

// The entity an unlabeled session syncs is read from the name devm gave
// it; the config session of before the rename is the config session.
func TestUnlabeledEntity(t *testing.T) {
	assert.Equal(t, "data", UnlabeledEntity(SyncSession{Name: "devm-web-data"}, "web"))
	assert.Equal(t, "api-cache", UnlabeledEntity(SyncSession{Name: "devm-web-api-cache"}, "web"))
	assert.Equal(t, syncname.ConfigSyncLabel, UnlabeledEntity(SyncSession{Name: "devm-config-web"}, "web"))
	assert.Equal(t, syncname.ConfigSyncLabel, UnlabeledEntity(SyncSession{Name: "devm-web-config-sync"}, "web"))
	assert.Equal(t, "", UnlabeledEntity(SyncSession{Name: "theirs"}, "web"), "a name devm does not make names no entity")
}

// controlCalls is every call fake saw but its status and progress reads.
func controlCalls(fake *fakeExec) [][]string {
	var out [][]string
	for _, c := range fake.calls {
		if len(c.args) >= 2 && c.args[1] == "list" {
			continue
		}
		out = append(out, c.args)
	}
	return out
}

func TestFindSession(t *testing.T) {
	key := "/bin/mutagen sync list --label-selector devm-project=p,devm-entity=e --template {{json .}}"
	fake := newFakeExec()
	fake.stdout[key] = `[{"identifier":"s1","name":"devm-p-e","labels":{"devm-project":"p","devm-entity":"e"}}]`
	cli := &CLI{Binary: "/bin/mutagen", Exec: fake.Run}
	s, err := cli.FindSession(context.Background(), "p", "e")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Equal(t, "s1", s.ID)

	fake.stdout[key] = `[]`
	s, err = cli.FindSession(context.Background(), "p", "e")
	require.NoError(t, err)
	assert.Nil(t, s, "no session is not an error")

	// devm creates one session per project and entity; two is a state it
	// does not know how to act on.
	fake.stdout[key] = `[{"identifier":"s1","name":"devm-p-e"},{"identifier":"s2","name":"devm-p-e"}]`
	_, err = cli.FindSession(context.Background(), "p", "e")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s1")
	assert.Contains(t, err.Error(), "s2")
}
