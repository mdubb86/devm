package host

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/mutagentest"
	"github.com/mdubb86/devm/internal/reconcile"
)

// A live reconcile checks a repo that came from a Mac mirror, and sets
// origin, with start's code: the check runs the guest's git once the
// sync session has been flushed; origin is set at once.
func TestGuestRepos_DoWhatAStartDoes(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "extra", mutagen.SyncSession{ID: "sess-extra", Name: mutagen.SessionName("myproj", "extra"), BetaHost: guesthost.For("myproj")})}}
	var scripts []string
	var flushedFirst bool
	exec := reconcile.RunScript(func(script string) (string, string, int, error) {
		scripts = append(scripts, script)
		flushedFirst = len(sc.flushCalls) > 0
		return "", "", 0, nil
	})
	repos := guestRepos{cli: sc.build()}

	require.NoError(t, repos.CheckOnceSynced(context.Background(), exec, "myproj", "extra", "/home/devm/extra", "/mirror/extra"))
	require.Len(t, scripts, 1)
	assert.Contains(t, scripts[0], "rev-parse --verify 'HEAD^{commit}'")
	assert.Contains(t, scripts[0], "'/home/devm/extra'")
	assert.True(t, flushedFirst, "the session is flushed before the check")
	assert.Equal(t, []string{"sess-extra"}, sc.flushCalls)

	scripts = nil
	require.NoError(t, repos.SetOrigin(context.Background(), exec, "other", "/home/devm/other", "https://github.com/me/other.git"))
	require.Len(t, scripts, 1)
	assert.True(t, strings.Contains(scripts[0], "remote set-url origin") && strings.Contains(scripts[0], "https://github.com/me/other.git"))
	assert.Equal(t, []string{"sess-extra"}, sc.flushCalls, "setting origin waits for no sync")
}

// A paused session cannot fill the guest, so nothing is checked.
func TestGuestRepos_PausedSessionIsAnError(t *testing.T) {
	sc := &scriptedCLI{listSessions: []mutagen.SyncSession{mutagentest.Labelled("myproj", "extra", mutagen.SyncSession{ID: "sess-extra", Name: mutagen.SessionName("myproj", "extra"), Paused: true, BetaHost: guesthost.For("myproj")})}}
	exec := reconcile.RunScript(func(script string) (string, string, int, error) {
		t.Errorf("unexpected guest script: %s", script)
		return "", "", 0, nil
	})
	err := guestRepos{cli: sc.build()}.CheckOnceSynced(context.Background(), exec, "myproj", "extra", "/home/devm/extra", "/mirror/extra")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "paused")
}
