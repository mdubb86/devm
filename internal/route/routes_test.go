package route

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

func TestRoutes_Apply_AddsEntries(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{
		{Hostname: "app.test", BackendPort: 51001},
	}))
	got, ok := r.Lookup("app.test", "")
	assert.True(t, ok)
	assert.Equal(t, 51001, got.BackendPort)
}

func TestRoutes_Apply_ReplacesProjectEntries(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{
		{Hostname: "app.test", BackendPort: 51001, Project: "p1"},
		{Hostname: "api.test", BackendPort: 51002, Project: "p1"},
	}))
	require.NoError(t, r.Apply("p1", []Route{
		{Hostname: "app.test", BackendPort: 51003, Project: "p1"},
	}))
	_, ok := r.Lookup("api.test", "")
	assert.False(t, ok, "api.test should have been removed")
	got, ok := r.Lookup("app.test", "")
	assert.True(t, ok)
	assert.Equal(t, 51003, got.BackendPort)
}

func TestRoutes_Apply_DoesNotTouchOtherProjects(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{{Hostname: "p1.test", BackendPort: 51001}}))
	require.NoError(t, r.Apply("p2", []Route{{Hostname: "p2.test", BackendPort: 51002}}))
	require.NoError(t, r.Apply("p1", []Route{{Hostname: "p1-new.test", BackendPort: 51003}}))

	_, ok := r.Lookup("p2.test", "")
	assert.True(t, ok, "p2 routes should be untouched when p1 re-applies")
}

func TestRoutes_Remove_DropsProjectEntries(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{{Hostname: "app.test", BackendPort: 51001}}))
	require.NoError(t, r.Apply("p2", []Route{{Hostname: "other.test", BackendPort: 51002}}))
	r.Remove("p1")
	_, ok := r.Lookup("app.test", "")
	assert.False(t, ok)
	_, ok = r.Lookup("other.test", "")
	assert.True(t, ok, "removing p1 must not touch p2")
}

func TestRoutes_BackendHost_PreservedInLookup(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{
		{Hostname: "app.test", BackendHost: "192.168.64.5", BackendPort: 3000},
	}))
	got, ok := r.Lookup("app.test", "")
	assert.True(t, ok)
	assert.Equal(t, "192.168.64.5", got.BackendHost)
	assert.Equal(t, 3000, got.BackendPort)
}

func TestRoutesLookupExcludesDirect(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("proj", []Route{
		{Hostname: "web.test", BackendPort: 8080, Project: "proj"},
		{Hostname: "db.test", BackendPort: 54322, Direct: true, Project: "proj"},
	}))

	// Proxy dial path: proxied host resolves, direct host does NOT.
	_, ok := r.Lookup("web.test", "")
	assert.True(t, ok, "proxied route must be dialable")
	_, ok = r.Lookup("db.test", "")
	assert.False(t, ok, "direct route must be excluded from the proxy dial path")

	// The route table still holds the direct route, flag intact —
	// excluded from the proxy dial path, not dropped.
	dr, ok := findRoute(r, "db.test")
	assert.True(t, ok)
	assert.Equal(t, "proj", dr.Project)
	assert.True(t, dr.Direct)
	// A proxied host carries no direct flag.
	wr, ok := findRoute(r, "web.test")
	assert.True(t, ok)
	assert.False(t, wr.Direct)

	// AllByProject still lists both (for the admin/status view).
	all := r.AllByProject()
	assert.Len(t, all["proj"], 2)
}

func TestRoutes_Lookup_ScopedByProject(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{
		{Hostname: "app.test", BackendPort: 51001, Project: "p1"},
	}))

	// Correct project — resolves.
	got, ok := r.Lookup("app.test", "p1")
	assert.True(t, ok)
	assert.Equal(t, 51001, got.BackendPort)

	// Wrong project — isolation guarantee: refused even though the
	// hostname exists in the table.
	_, ok = r.Lookup("app.test", "p2")
	assert.False(t, ok, "a route owned by p1 must not resolve for p2's dest-IP scope")

	// Empty project — skips the scope check (back-compat / DNS-style
	// callers that establish project scope some other way).
	_, ok = r.Lookup("app.test", "")
	assert.True(t, ok)
}

func TestRoutes_ConcurrentReadWrite_NoRace(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p1", []Route{{Hostname: "app.test", BackendPort: 51001, Project: "p1"}}))

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); r.Lookup("app.test", "") }()
		go func() {
			defer wg.Done()
			_ = r.Apply("p1", []Route{{Hostname: "app.test", BackendPort: 51001, Project: "p1"}})
		}()
	}
	wg.Wait()
}

func TestRoutes_Apply_CollisionRejectsSecondProject(t *testing.T) {
	r := New(identity.Prod.TLD)
	err := r.Apply("alpha", []Route{{Hostname: "api.shared.test", Project: "alpha"}})
	require.NoError(t, err)

	err = r.Apply("beta", []Route{{Hostname: "api.shared.test", Project: "beta"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.shared.test")
	assert.Contains(t, err.Error(), "alpha") // names owning project
	assert.Contains(t, err.Error(), "beta")  // names attempting project

	// Alpha's route survives — Apply was atomic.
	got, ok := r.hostnameToRoute["api.shared.test"]
	require.True(t, ok)
	assert.Equal(t, "alpha", got.Project)
}

func TestRoutes_Apply_SameProjectReapplyAllowed(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{{Hostname: "api.alpha.test", Project: "alpha"}}))
	// Reapply with a different set — allowed.
	require.NoError(t, r.Apply("alpha", []Route{{Hostname: "web.alpha.test", Project: "alpha"}}))
	_, oldOK := r.hostnameToRoute["api.alpha.test"]
	_, newOK := r.hostnameToRoute["web.alpha.test"]
	assert.False(t, oldOK, "reapply should clear old hostnames")
	assert.True(t, newOK)
}

func TestRoutes_Apply_LANMapPopulatedForExposeHost(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "public.alpha.test", Project: "alpha", ExposeHost: true},
		{Hostname: "private.alpha.test", Project: "alpha", ExposeHost: false},
	}))
	_, publicLAN := r.LANLookup("public.alpha.test")
	_, privateLAN := r.LANLookup("private.alpha.test")
	assert.True(t, publicLAN, "ExposeHost=true should register in LAN map")
	assert.False(t, privateLAN, "ExposeHost=false should NOT be in LAN map")
	assert.Equal(t, 1, r.CountLANRoutes())
}

func TestRoutes_Remove_ClearsLANMap(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{{Hostname: "x.alpha.test", Project: "alpha", ExposeHost: true}}))
	assert.Equal(t, 1, r.CountLANRoutes())
	r.Remove("alpha")
	assert.Equal(t, 0, r.CountLANRoutes())
	_, ok := r.LANLookup("x.alpha.test")
	assert.False(t, ok)
}

// TestRoutes_Apply_PreservesReservedRoutes pins the fix for the Task 6
// regression: a reserved route registered outside Apply (the way
// startVM registers _devm.<project>.test) must survive a later
// Apply call for the same project — a start, reconcile or stop calls
// Apply with only the project's user-declared routes, and none of them
// know about the reserved route.
func TestRoutes_Apply_PreservesReservedRoutes(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.ApplyReserved("proj-a", Route{
		Hostname:    "_devm.proj-a.test",
		BackendHost: "127.0.0.1",
		BackendPort: DevmServePort,
		Project:     "proj-a",
	}))

	// A caller's Apply — built purely from devm.yaml's services block,
	// same as every real caller — must not wipe the reserved route.
	require.NoError(t, r.Apply("proj-a", []Route{
		{Hostname: "app.proj-a.test", BackendPort: 3000, Project: "proj-a"},
	}))

	reserved, ok := r.hostnameToRoute["_devm.proj-a.test"]
	require.True(t, ok, "reserved route must survive Apply")
	assert.Equal(t, "proj-a", reserved.Project)
	assert.Equal(t, DevmServePort, reserved.BackendPort)

	// The user route landed too.
	got, ok := r.Lookup("app.proj-a.test", "")
	assert.True(t, ok)
	assert.Equal(t, 3000, got.BackendPort)

	// AllByProject reflects both.
	all := r.AllByProject()
	assert.Len(t, all["proj-a"], 2)

	// A second Apply (simulating a `devm reconcile` later in the VM's
	// life) still preserves it.
	require.NoError(t, r.Apply("proj-a", []Route{
		{Hostname: "web.proj-a.test", BackendPort: 4000, Project: "proj-a"},
	}))
	reserved, ok = r.hostnameToRoute["_devm.proj-a.test"]
	require.True(t, ok, "reserved route must survive a second Apply")
	assert.Equal(t, "proj-a", reserved.Project)
	_, ok = r.hostnameToRoute["app.proj-a.test"]
	assert.False(t, ok, "the prior user route must still be replaced, not accumulated")
}

// TestRoutes_Apply_PreservesReservedPreviewRoute pins that the
// preview.<project>.<tld> reservation, installed outside Apply, survives
// a later Apply of user routes (IsReserved carry-over).
func TestRoutes_Apply_PreservesReservedPreviewRoute(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.ApplyReserved("proj-a", ReservedPreview("proj-a", "127.42.0.1", identity.Prod.TLD)))
	host := "preview.proj-a." + identity.Prod.TLD

	require.NoError(t, r.Apply("proj-a", []Route{
		{Hostname: "app.proj-a.test", BackendPort: 3000, Project: "proj-a"},
	}))

	reserved, ok := r.hostnameToRoute[host]
	require.True(t, ok, "reserved preview route must survive Apply")
	assert.Equal(t, DevmServePort, reserved.BackendPort)
	assert.Equal(t, "127.42.0.1", reserved.BackendHost)
	_, ok = r.hostnameToRoute["app.proj-a.test"]
	assert.True(t, ok, "user route must land alongside the reserved route")
}

// TestRoutes_Apply_RejectsReservedHostnameInBatch pins that a caller
// cannot smuggle a reserved hostname through the public Apply path —
// only ApplyReserved (server-internal, used by startVM) may set
// one.
func TestRoutes_Apply_RejectsReservedHostnameInBatch(t *testing.T) {
	r := New(identity.Prod.TLD)
	err := r.Apply("proj-a", []Route{
		{Hostname: "_devm.foo.test", BackendPort: 8940, Project: "proj-a"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "_devm.foo.test")
	assert.Contains(t, err.Error(), "reserved")

	// Nothing was stored — the whole batch is rejected, not just the
	// offending item.
	_, ok := r.hostnameToRoute["_devm.foo.test"]
	assert.False(t, ok)
}

// findRoute looks a hostname up across every project in the route
// table. Tests use it to observe routes the proxy dial path
// deliberately excludes (direct services), which Lookup won't return.
func findRoute(r *Routes, hostname string) (Route, bool) {
	for _, routes := range r.AllByProject() {
		for _, rt := range routes {
			if rt.Hostname == hostname {
				return rt, true
			}
		}
	}
	return Route{}, false
}

// ---------- Wildcard lookup fallback (Task 2) ----------

func TestRoutes_WildcardLookup_ConcreteHits(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
	}))
	got, ok := r.Lookup("k3x9p2.pieces.test", "p")
	require.True(t, ok, "concrete name under *.pieces.test must hit via wildcard fallback")
	assert.Equal(t, 8791, got.BackendPort)
	assert.Equal(t, "*.pieces.test", got.Hostname, "fallback returns the wildcard route, not a synthetic concrete one")
}

func TestRoutes_WildcardLookup_ExactBeatsWildcardSameProject(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
		{Hostname: "admin.pieces.test", BackendPort: 8792, Project: "p"},
	}))
	got, ok := r.Lookup("admin.pieces.test", "p")
	require.True(t, ok)
	assert.Equal(t, 8792, got.BackendPort, "exact must win over wildcard within the same project")
}

func TestRoutes_WildcardLookup_BareHostNoFallback(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
	}))
	_, ok := r.Lookup("pieces.test", "p")
	assert.False(t, ok, "bare suffix must not match a wildcard — TLS semantics require one consumed label")
}

func TestRoutes_WildcardLookup_NoDeeperMatch(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
	}))
	_, ok := r.Lookup("a.b.pieces.test", "p")
	assert.False(t, ok, "deeper host must not match a one-label wildcard (TLS semantics)")
}

func TestRoutes_WildcardLookup_IsolationRefusesCrossProject(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("a", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "a"},
	}))
	_, ok := r.Lookup("k3x9p2.pieces.test", "b")
	assert.False(t, ok, "wildcard match must honor project isolation just like an exact match")
}

func TestRoutes_WildcardLookup_CaseFolded(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
	}))
	got, ok := r.Lookup("K3X9P2.Pieces.TEST", "p")
	require.True(t, ok, "wildcard match must be case-insensitive")
	assert.Equal(t, 8791, got.BackendPort)
}

func TestRoutes_WildcardLookup_TrailingDotNormalized(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
	}))
	got, ok := r.Lookup("k3x9p2.pieces.test.", "p")
	require.True(t, ok, "trailing dot is legal HTTP; must be normalized before fallback")
	assert.Equal(t, 8791, got.BackendPort)
}

func TestRoutes_WildcardLookup_ExactCaseFolded(t *testing.T) {
	// Case folding applies to the exact map too, so a route registered
	// as lowercase matches a Host header in mixed case — otherwise
	// wildcard case folding would hide a same-hostname casing bug.
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "api.test", BackendPort: 8080, Project: "p"},
	}))
	got, ok := r.Lookup("API.test", "p")
	require.True(t, ok, "exact match must be case-insensitive")
	assert.Equal(t, 8080, got.BackendPort)
}

func TestRoutes_LANLookup_WildcardMatches(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p", ExposeHost: true},
	}))
	got, ok := r.LANLookup("k3x9p2.pieces.test")
	require.True(t, ok)
	assert.Equal(t, 8791, got.BackendPort)
}

// ---------- Apply cross-project shadow conflicts (Task 3) ----------

func TestApply_RejectsIncomingWildcardOverOtherProjectExact(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "admin.pieces.test", Project: "alpha"},
	}))
	err := r.Apply("beta", []Route{
		{Hostname: "*.pieces.test", Project: "beta"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "*.pieces.test")
	assert.Contains(t, err.Error(), "admin.pieces.test")
	assert.Contains(t, err.Error(), "alpha")
	assert.Contains(t, err.Error(), "beta")

	// Pre-existing route survives — Apply was atomic.
	_, ok := r.hostnameToRoute["admin.pieces.test"]
	assert.True(t, ok, "alpha's exact route must survive a failed cross-project wildcard register")
	_, wildOK := r.hostnameToRoute["*.pieces.test"]
	assert.False(t, wildOK, "beta's wildcard must not land in the map after a rejected Apply")
}

func TestApply_RejectsIncomingExactUnderOtherProjectWildcard(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "*.pieces.test", Project: "alpha"},
	}))
	err := r.Apply("beta", []Route{
		{Hostname: "admin.pieces.test", Project: "beta"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "admin.pieces.test")
	assert.Contains(t, err.Error(), "*.pieces.test")
	assert.Contains(t, err.Error(), "alpha")
	assert.Contains(t, err.Error(), "beta")

	got, ok := r.hostnameToRoute["*.pieces.test"]
	assert.True(t, ok)
	assert.Equal(t, "alpha", got.Project)
}

func TestApply_RejectsIdenticalWildcardsAcrossProjects(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "*.pieces.test", Project: "alpha"},
	}))
	err := r.Apply("beta", []Route{
		{Hostname: "*.pieces.test", Project: "beta"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "*.pieces.test")
	assert.Contains(t, err.Error(), "alpha")
	assert.Contains(t, err.Error(), "beta")
}

func TestApply_AllowsSameProjectExactUnderOwnWildcard(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("p", []Route{
		{Hostname: "*.pieces.test", BackendPort: 8791, Project: "p"},
		{Hostname: "admin.pieces.test", BackendPort: 8792, Project: "p"},
	}))
	// Exact wins at lookup; wildcard still covers the rest.
	exact, ok := r.Lookup("admin.pieces.test", "p")
	require.True(t, ok)
	assert.Equal(t, 8792, exact.BackendPort)
	other, ok := r.Lookup("k3x9p2.pieces.test", "p")
	require.True(t, ok)
	assert.Equal(t, 8791, other.BackendPort)
}

// ---------- FindOwningProject (zone ownership) ----------

func TestRoutes_FindOwningProject_ExactHit(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("wildprobe", []Route{
		{Hostname: "links.wildprobe.test", Project: "wildprobe"},
	}))
	got, ok := r.FindOwningProject("links.wildprobe.test")
	require.True(t, ok)
	assert.Equal(t, "wildprobe", got)
}

func TestRoutes_FindOwningProject_WildcardConcreteHit(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("wildprobe", []Route{
		{Hostname: "*.pieces.test", Project: "wildprobe"},
	}))
	got, ok := r.FindOwningProject("k3x9p2.pieces.test")
	require.True(t, ok)
	assert.Equal(t, "wildprobe", got)
}

func TestRoutes_FindOwningProject_BareSuffixHit(t *testing.T) {
	// The bare suffix of a wildcard has no HTTP backend (TLS
	// semantics exclude it from Routes.Lookup) but DNS still needs
	// to point it at the owning project so the ProxyServer answers
	// 502 rather than DNS NXDOMAIN'ing it.
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("wildprobe", []Route{
		{Hostname: "*.pieces.test", Project: "wildprobe"},
	}))
	got, ok := r.FindOwningProject("pieces.test")
	require.True(t, ok)
	assert.Equal(t, "wildprobe", got)
}

func TestRoutes_FindOwningProject_DeeperUnderWildcardHit(t *testing.T) {
	// Deeper-than-one-label names (`a.b.pieces.test`) don't match
	// `*.pieces.test` via Lookup, but FindOwningProject still points
	// them at the zone owner so the ProxyServer can 502 instead of
	// the operator seeing NXDOMAIN.
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("wildprobe", []Route{
		{Hostname: "*.pieces.test", Project: "wildprobe"},
	}))
	got, ok := r.FindOwningProject("a.b.pieces.test")
	require.True(t, ok)
	assert.Equal(t, "wildprobe", got)
}

func TestRoutes_FindOwningProject_NoOwner(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "*.pieces.test", Project: "alpha"},
	}))
	_, ok := r.FindOwningProject("unrelated.widgets.test")
	assert.False(t, ok)
}

func TestRoutes_FindOwningProject_CaseFolded(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("wildprobe", []Route{
		{Hostname: "*.pieces.test", Project: "wildprobe"},
	}))
	got, ok := r.FindOwningProject("K3X9P2.PIECES.TEST")
	require.True(t, ok)
	assert.Equal(t, "wildprobe", got)
}

func TestApply_AllowsDisjointWildcardsAcrossProjects(t *testing.T) {
	r := New(identity.Prod.TLD)
	require.NoError(t, r.Apply("alpha", []Route{
		{Hostname: "*.pieces.test", Project: "alpha"},
	}))
	require.NoError(t, r.Apply("beta", []Route{
		{Hostname: "*.widgets.test", Project: "beta"},
	}))
	_, okA := r.hostnameToRoute["*.pieces.test"]
	_, okB := r.hostnameToRoute["*.widgets.test"]
	assert.True(t, okA)
	assert.True(t, okB)
}

// ReplaceProject gives a hostname to the project whose set carries it
// last: replacing or removing the project that had it before leaves it
// alone.
func TestRoutes_ReplaceProject_HostnameMovesToTheLastSetThatCarriesIt(t *testing.T) {
	r := New(identity.Prod.TLD)
	r.ReplaceProject("a", []Route{{Hostname: "web.x.test", BackendHost: "127.42.0.3", BackendPort: 80, Project: "a", ExposeHost: true}})
	moved := Route{Hostname: "web.x.test", BackendHost: "127.42.0.4", BackendPort: 80, Project: "b", ExposeHost: true}
	r.ReplaceProject("b", []Route{moved})

	r.ReplaceProject("a", nil)
	owner, ok := r.FindOwningProject("web.x.test")
	require.True(t, ok)
	assert.Equal(t, "b", owner)
	lan, ok := r.LANLookup("web.x.test")
	require.True(t, ok)
	assert.Equal(t, moved, lan)

	r.Remove("a")
	owner, ok = r.FindOwningProject("web.x.test")
	require.True(t, ok)
	assert.Equal(t, "b", owner)
	assert.Equal(t, map[string][]Route{"b": {moved}}, r.AllByProject())

	r.ReplaceProject("c", []Route{{Hostname: "web.x.test", BackendHost: "127.42.0.5", BackendPort: 80, Project: "c"}})
	_, ok = r.LANLookup("web.x.test")
	assert.False(t, ok, "a hostname that moved to a project that does not expose it is off the LAN")
	assert.Equal(t, map[string][]Route{
		"b": {},
		"c": {{Hostname: "web.x.test", BackendHost: "127.42.0.5", BackendPort: 80, Project: "c"}},
	}, r.AllByProject())
}
