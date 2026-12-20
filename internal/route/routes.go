// Package route is the daemon's hostname routing: the route table the
// proxy and DNS read, the reserved hostnames the daemon owns, and the
// reverse-proxy dispatch that carries a request to its route's backend.
package route

import (
	"fmt"
	"strings"
	"sync"
)

// Route is one hostname → backend mapping.
type Route struct {
	Hostname    string `json:"hostname"`
	BackendHost string `json:"backend_host,omitempty"` // empty only for a direct route, which is never dialed
	BackendPort int    `json:"backend_port"`
	// Direct marks a service reached directly at the VM's IP (no proxy).
	// The HTTP proxy refuses to dial it; DNS answers VM_IP for it.
	Direct  bool   `json:"direct,omitempty"`
	Project string `json:"project,omitempty"` // owning project; used by DNS to find the VM IP
	// ExposeHost mirrors Service.ExposeHost — true when this route
	// participates in the shared LAN dispatcher (0.0.0.0:42000).
	ExposeHost bool `json:"expose_host,omitempty"`
}

// Routes is the daemon's thread-safe in-memory route table. The
// proxy reads on every request via Lookup; the admin API mutates
// via Apply/Remove.
type Routes struct {
	mu sync.RWMutex
	// projectsToHostnames lets us efficiently remove all routes for
	// a project on teardown.
	projectsToHostnames map[string][]string
	// hostnameToRoute is the lookup path the proxy hits per request.
	hostnameToRoute map[string]Route
	// lanHostnameToRoute is the parallel opt-in map read by the LAN
	// dispatcher. Populated in Apply for routes with ExposeHost=true.
	lanHostnameToRoute map[string]Route
	// tld is this daemon identity's TLD ("test" for prod, "e2e.test"
	// for the e2e slot). Used by Apply to recognize the reserved
	// files.<project>.<tld> hostname regardless of which identity
	// slot the daemon is running as.
	tld string
	// onChange, when set, is called with the project after each write
	// to its routes, once the lock is released.
	onChange func(project string)
}

// New returns an empty route table for a daemon identity whose TLD is
// tld.
func New(tld string) *Routes {
	return &Routes{
		projectsToHostnames: make(map[string][]string),
		hostnameToRoute:     make(map[string]Route),
		lanHostnameToRoute:  make(map[string]Route),
		tld:                 tld,
	}
}

// HostnameCollisionError is Apply refusing a hostname the project
// cannot have: another project holds it or a wildcard overlapping it, or
// devm reserves it. The project's config decides it, so it is the
// user's to fix.
type HostnameCollisionError struct {
	Hostname string
	Reason   string
}

func (e *HostnameCollisionError) Error() string { return e.Reason }

// Apply replaces the named project's user-declared route set with the
// given items. Routes whose hostname is reserved (starts with
// "_devm.") are managed by the daemon internally (see startVM's
// ReservedHealth registration, installed via ApplyReserved)
// and survive Apply calls. Callers should not include reserved
// hostnames in items — Apply rejects any batch that does, since only
// server-internal callers register a reserved route, through that
// other path.
//
// Returns a *HostnameCollisionError — without mutating any state — if
// any incoming hostname is already owned by a different project, or if
// items contains a reserved hostname.
func (r *Routes) Apply(projectID string, items []Route) (err error) {
	defer func() {
		if err == nil {
			r.changed(projectID)
		}
	}()
	// DNS and TLS hostnames are case-insensitive. Normalize every
	// incoming hostname once at ingress so every downstream map key,
	// collision check, and reservation check compares lowercase to
	// lowercase and Lookup's lowercase key always hits the stored
	// route — including for wildcards.
	for i := range items {
		items[i].Hostname = strings.ToLower(items[i].Hostname)
	}
	for _, item := range items {
		if strings.HasPrefix(item.Hostname, ReservedPrefix) {
			return &HostnameCollisionError{Hostname: item.Hostname, Reason: fmt.Sprintf(
				"hostname %q is reserved for daemon-internal routes (prefix %q) and cannot be set via Apply",
				item.Hostname, ReservedPrefix,
			)}
		}
	}

	// Reject any incoming item whose hostname matches a reserved
	// route name (filestash files.<project>.<tld> or preview
	// preview.<project>.<tld>) for THIS project. Exact-match (not prefix),
	// so user-owned hostnames like files.mysite.com stay valid.
	for _, item := range items {
		if IsReservedFilesHostname(item.Hostname, projectID, r.tld) {
			return &HostnameCollisionError{Hostname: item.Hostname, Reason: FormatReservedFilesCollisionError(item.Hostname).Error()}
		}
		if IsReservedPreviewHostname(item.Hostname, projectID, r.tld) {
			return &HostnameCollisionError{Hostname: item.Hostname, Reason: FormatReservedPreviewCollisionError(item.Hostname).Error()}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Collision check first — atomic. If any incoming hostname is
	// already owned by a different project, reject the whole batch
	// without mutating either map.
	for _, item := range items {
		if existing, ok := r.hostnameToRoute[item.Hostname]; ok {
			if existing.Project != projectID {
				return &HostnameCollisionError{Hostname: item.Hostname, Reason: fmt.Sprintf(
					"hostname %q already registered by project %q — cannot register under %q",
					item.Hostname, existing.Project, projectID,
				)}
			}
		}
	}

	// Cross-project wildcard shadow check — atomic. An incoming
	// wildcard that would cover another project's exact (or vice
	// versa) is refused: isolation works at runtime, but the
	// operator intent is ambiguous and surprising ("my route
	// stopped answering"). Same-project co-declaration is allowed
	// — exact wins at lookup and the author clearly meant to carve
	// one out of the wildcard.
	for _, item := range items {
		if strings.HasPrefix(item.Hostname, "*.") {
			// Incoming wildcard: reject if any existing exact in
			// another project falls under this pattern.
			for h, existing := range r.hostnameToRoute {
				if existing.Project == projectID {
					continue
				}
				if strings.HasPrefix(h, "*.") {
					continue // same-pattern wildcard would have been caught above
				}
				if wild, ok := wildcardOf(h); ok && wild == item.Hostname {
					return &HostnameCollisionError{Hostname: item.Hostname, Reason: fmt.Sprintf(
						"wildcard %q (project %q) would shadow exact %q registered by project %q — cross-project wildcard overlaps are refused",
						item.Hostname, projectID, h, existing.Project,
					)}
				}
			}
		} else {
			// Incoming exact: reject if any existing wildcard in
			// another project would cover this hostname.
			if wild, ok := wildcardOf(item.Hostname); ok {
				if existing, present := r.hostnameToRoute[wild]; present && existing.Project != projectID {
					return &HostnameCollisionError{Hostname: item.Hostname, Reason: fmt.Sprintf(
						"exact %q (project %q) is already covered by wildcard %q registered by project %q — cross-project wildcard overlaps are refused",
						item.Hostname, projectID, wild, existing.Project,
					)}
				}
			}
		}
	}

	// Gather this project's currently-registered reserved routes so
	// they survive the swap below — Apply only ever replaces the
	// project's user-declared routes.
	var reserved []Route
	for _, h := range r.projectsToHostnames[projectID] {
		if IsReserved(h, projectID, r.tld) {
			if rt, ok := r.hostnameToRoute[h]; ok {
				reserved = append(reserved, rt)
			}
		}
	}

	// Clear this project's prior hostnames from both maps.
	for _, h := range r.projectsToHostnames[projectID] {
		delete(r.hostnameToRoute, h)
		delete(r.lanHostnameToRoute, h)
	}

	hostnames := make([]string, 0, len(items)+len(reserved))
	for _, item := range items {
		r.hostnameToRoute[item.Hostname] = item
		if item.ExposeHost {
			r.lanHostnameToRoute[item.Hostname] = item
		}
		hostnames = append(hostnames, item.Hostname)
	}
	// Re-add the reserved routes gathered above. They cannot arrive in
	// `items` (the reservation check at the top of Apply rejects any
	// reserved hostname in the input), and the clear loop above just
	// dropped them from the maps, so this loop is what carries them
	// across an Apply.
	for _, rt := range reserved {
		r.hostnameToRoute[rt.Hostname] = rt
		if rt.ExposeHost {
			r.lanHostnameToRoute[rt.Hostname] = rt
		}
		hostnames = append(hostnames, rt.Hostname)
	}
	r.projectsToHostnames[projectID] = hostnames
	return nil
}

// ApplyReserved registers a single daemon-managed reserved route
// for projectID, without touching the project's user-declared routes.
// hostname must belong to one of the two reserved-route families (see
// IsReserved): the underscore-prefixed synthetic routes
// (ReservedHealth) or the exact files.<project>.<tld> and
// preview.<project>.<tld> routes (ReservedFilestash, ReservedPreview).
// This is the "different path" reserved routes use instead of Apply —
// callers are startVM and installProjectRoutes, registering
// ReservedHealth, ReservedFilestash and ReservedPreview.
// Re-registering the same hostname (e.g. a second startVM for a
// project whose reserved route is already present) replaces it in
// place rather than duplicating the projectsToHostnames entry.
func (r *Routes) ApplyReserved(projectID string, route Route) (err error) {
	defer func() {
		if err == nil {
			r.changed(projectID)
		}
	}()
	if !IsReserved(route.Hostname, projectID, r.tld) {
		return fmt.Errorf(
			"ApplyReserved: hostname %q is not a recognized daemon-reserved route for project %q",
			route.Hostname, projectID,
		)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.hostnameToRoute[route.Hostname]; ok && existing.Project != projectID {
		return fmt.Errorf(
			"hostname %q already registered by project %q — cannot register under %q",
			route.Hostname, existing.Project, projectID,
		)
	}

	r.hostnameToRoute[route.Hostname] = route
	if route.ExposeHost {
		r.lanHostnameToRoute[route.Hostname] = route
	}

	for _, h := range r.projectsToHostnames[projectID] {
		if h == route.Hostname {
			return nil // already tracked; in-place replace above is enough
		}
	}
	r.projectsToHostnames[projectID] = append(r.projectsToHostnames[projectID], route.Hostname)
	return nil
}

// Remove drops all routes for the project.
func (r *Routes) Remove(projectID string) {
	r.mu.Lock()
	r.dropLocked(projectID)
	r.mu.Unlock()
	r.changed(projectID)
}

// ReplaceProject sets project's route set to rs, reserved ones
// included, without the checks Apply makes: it copies a table that made
// them. An empty rs leaves the project an empty set, as Apply does.
//
// A hostname in rs that another project's set still lists is taken from
// that set: the copy's records of two projects can arrive in either
// order, and the one that carries a hostname last holds it, so a later
// replace or Remove of the other project leaves it alone.
func (r *Routes) ReplaceProject(project string, rs []Route) {
	r.mu.Lock()
	r.dropLocked(project)
	incoming := make(map[string]bool, len(rs))
	for _, rt := range rs {
		incoming[rt.Hostname] = true
		delete(r.lanHostnameToRoute, rt.Hostname)
	}
	for other, hosts := range r.projectsToHostnames {
		var kept []string
		for _, h := range hosts {
			if !incoming[h] {
				kept = append(kept, h)
			}
		}
		if len(kept) != len(hosts) {
			r.projectsToHostnames[other] = append([]string{}, kept...)
		}
	}
	hostnames := make([]string, 0, len(rs))
	for _, rt := range rs {
		r.hostnameToRoute[rt.Hostname] = rt
		if rt.ExposeHost {
			r.lanHostnameToRoute[rt.Hostname] = rt
		}
		hostnames = append(hostnames, rt.Hostname)
	}
	r.projectsToHostnames[project] = hostnames
	r.mu.Unlock()
	r.changed(project)
}

func (r *Routes) dropLocked(projectID string) {
	for _, h := range r.projectsToHostnames[projectID] {
		delete(r.hostnameToRoute, h)
		delete(r.lanHostnameToRoute, h)
	}
	delete(r.projectsToHostnames, projectID)
}

// SetOnChange sets the function called with the project after each
// write to its routes, once the lock is released. Set it before the
// table is shared.
func (r *Routes) SetOnChange(fn func(project string)) {
	r.onChange = fn
}

func (r *Routes) changed(project string) {
	if r.onChange != nil {
		r.onChange(project)
	}
}

// LANLookup returns the route for host from the LAN opt-in map — no
// per-project scope filter (LAN dispatch is Host-header only). An
// exact miss falls back to the one-label-stripped wildcard form,
// matching Lookup's semantics for user-declared wildcards with
// expose_host: true.
func (r *Routes) LANLookup(host string) (Route, bool) {
	host = normalizeHost(host)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if route, ok := r.lanHostnameToRoute[host]; ok {
		return route, true
	}
	if wild, ok := wildcardOf(host); ok {
		if route, ok := r.lanHostnameToRoute[wild]; ok {
			return route, true
		}
	}
	return Route{}, false
}

// CountLANRoutes returns the number of routes currently opted into the
// LAN dispatcher. Used by the LAN-listener lifecycle reconciler to
// decide whether the listener should be bound.
func (r *Routes) CountLANRoutes() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.lanHostnameToRoute)
}

// Lookup returns the route for the given host (port stripped), scoped
// to project: a route whose Project doesn't match the caller's project
// is refused even though the hostname exists — this is the isolation
// guarantee that keeps one project's proxy dispatch from ever
// reaching another project's backend. Pass "" to skip the project
// check (used by callers that have already established project scope
// some other way).
func (r *Routes) Lookup(host, project string) (Route, bool) {
	host = normalizeHost(host)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if route, ok := r.lookupLocked(host, project); ok {
		return route, true
	}
	if wild, ok := wildcardOf(host); ok {
		if route, ok := r.lookupLocked(wild, project); ok {
			return route, true
		}
	}
	return Route{}, false
}

// lookupLocked does the exact-match hit + Direct/isolation filtering
// shared by Lookup's exact pass and its wildcard-fallback pass. Must be
// called with r.mu held (read lock is sufficient; the caller already
// owns one).
func (r *Routes) lookupLocked(host, project string) (Route, bool) {
	route, ok := r.hostnameToRoute[host]
	if !ok || route.Direct {
		return Route{}, false // direct services are never proxy-dialed
	}
	if project != "" && route.Project != project {
		return Route{}, false // isolation guarantee: cross-project sneak-through denied
	}
	return route, true
}

// normalizeHost strips a port suffix, a single trailing dot (both
// legal in a Host header or URL authority), and lowercases the result
// so DNS/TLS case-insensitivity holds in the map lookup.
func normalizeHost(host string) string {
	host = StripPort(host)
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

// FindOwningProject returns the project that effectively owns the
// hostname — the DNS and SNI entry point for zones a project claims
// outside its own `<project>.<tld>` namespace. "Owns" means one of:
//   - an exact route hits (any project exact matching host);
//   - a wildcard route hits (host matches `*.<rest>` via one-label
//     strip);
//   - host falls under a wildcard's zone without a one-label match
//     — bare suffix (`*.pieces.test` ⟹ `pieces.test`) or deeper
//     (`*.pieces.test` ⟹ `a.b.pieces.test`). The concrete host
//     has no HTTP backend to dial, but the project needs it to
//     resolve to its own IP so the ProxyServer can 502 "no route"
//     rather than DNS NXDOMAIN'ing a name the operator can see on
//     the status table.
//
// No project-isolation argument: this is specifically the "whose
// zone is this" question, used by DNS (any project asks) and by the
// hairpin SNI gate (compares the answer to its own projectID). Apply
// already refuses cross-project wildcard overlaps, so the answer is
// unique.
//
// Returns ("", false) when no project claims the name.
func (r *Routes) FindOwningProject(host string) (string, bool) {
	host = normalizeHost(host)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if route, ok := r.hostnameToRoute[host]; ok {
		return route.Project, true
	}
	// Zone ownership via wildcards. Covers both the one-label-match
	// case (equivalent to Lookup's wildcardOf fallback) and the bare-
	// suffix + deeper cases that TLS wildcard semantics intentionally
	// miss but DNS still needs to answer for.
	for h, route := range r.hostnameToRoute {
		if !strings.HasPrefix(h, "*.") {
			continue
		}
		zone := h[len("*."):]
		if host == zone || strings.HasSuffix(host, "."+zone) {
			return route.Project, true
		}
	}
	return "", false
}

// wildcardOf returns the one-label-stripped wildcard form of host —
// `foo.pieces.test` → `*.pieces.test`. Returns ("", false) when host
// has no label to strip (bare TLD, empty), so a bare-suffix lookup
// like `pieces.test` never masquerades as a wildcard hit.
func wildcardOf(host string) (string, bool) {
	i := strings.IndexByte(host, '.')
	if i < 0 || i == len(host)-1 {
		return "", false
	}
	return "*." + host[i+1:], true
}

// AllByProject is used by GET /routes to render the full table.
// Returns a copy so callers can't mutate internals.
func (r *Routes) AllByProject() map[string][]Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]Route, len(r.projectsToHostnames))
	for proj := range r.projectsToHostnames {
		out[proj], _ = r.projectRoutesLocked(proj)
	}
	return out
}

// ProjectRoutes is a copy of project's route set, or false when it has
// none.
func (r *Routes) ProjectRoutes(project string) ([]Route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.projectRoutesLocked(project)
}

func (r *Routes) projectRoutesLocked(project string) ([]Route, bool) {
	hosts, ok := r.projectsToHostnames[project]
	if !ok {
		return nil, false
	}
	entries := make([]Route, 0, len(hosts))
	for _, h := range hosts {
		if route, ok := r.hostnameToRoute[h]; ok {
			entries = append(entries, route)
		}
	}
	return entries, true
}

// StripPort strips ":1234" from "host:1234".
func StripPort(host string) string {
	if i := strings.LastIndex(host, ":"); i >= 0 {
		port := host[i+1:]
		allDigits := len(port) > 0
		for _, c := range port {
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return host[:i]
		}
	}
	return host
}

// LANDispatchPort is the fixed port for the shared LAN dispatcher —
// binds on 0.0.0.0 so a LAN device (or a reverse proxy like NPM on a
// separate box) can reach devm's HTTP proxy without a per-project
// loopback address. Not configurable; a collision surfaces as a bind
// error from the start or reconcile that installs an exposed route.
const LANDispatchPort = 42000
