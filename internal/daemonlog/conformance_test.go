package daemonlog

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reviewedSite is one function and how many times it does the reviewed
// thing, with why.
type reviewedSite struct {
	count int
	why   string
}

// stdlibLogAllowed are the daemon functions that use the standard log
// package, and why.
var stdlibLogAllowed = map[string]reviewedSite{
	"internal/route/dispatch.go:NewErrorLog": {2, "http.Server's ErrorLog is a *log.Logger; its writer logs through slog with the project"},
}

// literalContexts are the daemon functions that log with a literal
// context.Background() or context.TODO(), so their records carry no
// project, and why no other context reaches them. An entry is for a
// site about no project; a site about one binds it instead.
var literalContexts = map[string]reviewedSite{
	"internal/host/folder_binding.go:DaemonFolderSkip":               {1, "the folder-binding scan skips a record of any folder, not the caller's project's; its callback takes no context"},
	"internal/host/host_watch.go:watcherDropped":                     {1, "daemon-wide watch stream; takes no context"},
	"internal/host/mutagen.go:startDetached":                         {2, "the mutagen daemon's wait goroutine: daemon-wide, no request"},
	"internal/host/proxy.go:ProxyServer.StartLANListener":            {1, "the daemon-wide LAN listener's serve loop serves every project and outlives the request that bound it"},
	"internal/host/softnet_reap.go:reapOrphanSoftnets":               {9, "startup reap of softnets no project owns"},
	"internal/host/softnet_reap.go:removeKilledSoftnetSock":          {6, "startup reap of softnets no project owns"},
	"internal/host/watchdog_helpers.go:KnownProjectNamesForWatchdog": {1, "lists every project: a failure to list is about none of them"},
	"internal/operator/server.go:Server.Listen":                      {1, "daemon-wide listener startup"},
	"internal/operator/sshconfig.go:operatorSSHConfig.follow":        {1, "daemon-wide ssh_config follower"},
	"internal/recipes/sync.go:Syncer.touchLastcheck":                 {1, "daemon-wide recipes sync"},
}

func scanTree(t *testing.T) scanCounts {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	dirs, err := daemonPackageDirs(root, "cmd", "internal")
	require.NoError(t, err)
	require.Contains(t, dirs, "internal/host", "the scan found no daemon packages")
	got, err := scanDaemonCode(root, dirs...)
	require.NoError(t, err)
	return got
}

// Daemon code logs through Infof, Warnf and Errorf, never the standard
// log package, so every record can carry the project its context binds.
func TestDaemonCodeDoesNotUseTheStandardLogPackage(t *testing.T) {
	assertReviewed(t, scanTree(t).stdlibLog, stdlibLogAllowed, "uses the standard log package; log with daemonlog.Infof/Warnf/Errorf(ctx, ...)")
}

// Every log call with a literal context is reviewed: a new one, or
// another in a reviewed function, fails until it is listed with why no
// context carrying the project reaches it.
func TestEveryLiteralContextIsReviewed(t *testing.T) {
	assertReviewed(t, scanTree(t).literalContext, literalContexts, "logs with a literal context.Background()/TODO(); pass the context in scope, or list it in literalContexts with why")
}

func assertReviewed(t *testing.T, got map[string]int, reviewed map[string]reviewedSite, what string) {
	t.Helper()
	for site, n := range got {
		want, ok := reviewed[site]
		if !ok {
			t.Errorf("%s %s (%d)", site, what, n)
			continue
		}
		assert.Equal(t, want.count, n, "%s: count changed; review it", site)
	}
	for site, r := range reviewed {
		assert.NotEmpty(t, r.why, site)
		assert.NotZero(t, got[site], "%s is reviewed but no longer does it; drop it", site)
	}
}
