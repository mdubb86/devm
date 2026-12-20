package route

import (
	"fmt"
	"strings"
)

// DevmServePort is the fixed port `devm serve` binds to inside every
// guest (see cmd/gdevm/serve.go's defaultServeAddr). It serves both the
// /v1/health endpoint and the preview file server, told apart by the
// Host header. Not configurable.
const DevmServePort = 8940

// FilestashServePort is the static port every devm guest's bundled
// filestash service listens on. Referenced by computeExposeMap (Mac
// softnet forward), ReservedFilestash (Mac-side reverse-proxy
// backend), and the guest-side systemd unit's ExecStart flags — all
// three MUST agree, and this constant is the single source.
const FilestashServePort = 8941

// ReservedPrefix marks a route as daemon-managed rather than
// user-declared (see ReservedHealth). User-declared hostnames must
// match [a-z0-9-]+ and can never start with "_", so this prefix can
// never collide with one.
const ReservedPrefix = "_devm."

// IsReserved reports whether hostname belongs to either family of
// daemon-managed reserved route: the underscore-prefixed synthetic
// routes (ReservedHealth) or the exact files.<project>.<tld> /
// preview.<project>.<tld> routes (ReservedFilestash, ReservedPreview) —
// the latter deliberately have no underscore prefix, since they must be
// normal hostnames a browser can reach. Apply's "carry reserved routes
// across the swap" step and ApplyReserved's own guard both need to
// recognize both families, or the files route would get silently
// dropped on the next start or reconcile.
func IsReserved(hostname, projectID, tld string) bool {
	return strings.HasPrefix(hostname, ReservedPrefix) || IsReservedFilesHostname(hostname, projectID, tld) ||
		IsReservedPreviewHostname(hostname, projectID, tld)
}

// ReservedHealth builds the synthetic route that reaches a
// project's devm-serve /v1/health endpoint through the same
// reverse-proxy path a browser takes. The underscore prefix keeps
// it outside the user-hostname grammar ([a-z0-9-]+), so it can never
// collide with a user-declared hostname. Not Direct — a request must
// exercise the proxy, not bypass it — and not ExposeHost — this is a
// loopback-only health check, never LAN-exposed.
//
// BackendHost is projectIP, not "127.0.0.1": `devm serve` binds guest
// loopback:DevmServePort inside the VM, and this route is dialed by
// the Mac daemon's own proxy process, whose loopback is a different
// machine entirely. projectIP is the Mac-side loopback alias softnet
// forwards to the guest (see computeExposeMap, which exposes
// DevmServePort on it) — the same substitution proxied user routes get
// from applyProjectRoutes, baked in here directly since
// ApplyReserved bypasses it.
//
// tld is the daemon identity's TLD (identity.Config.TLD — "test" for
// prod, "e2e.test" for the e2e slot): the reserved hostname must match
// whatever TLD this daemon actually resolves, or a request for it
// never matches a route.
//
// The "_devm." underscore prefix is what makes the hostname synthetic
// and un-collide-able with user hostnames (user hostnames must match
// [a-z0-9]). RFC 1035's strict hostname grammar rejects underscores in
// labels, but every resolver in devm's path — the daemon's own DNS
// server, softnet's DNS shim, and Go's net.Dial with an explicit Host
// header — accepts them without normalization. Middleware or logging
// systems outside devm that run this hostname through a strict
// validator will drop it; keep that in mind if the reserved route is
// ever exposed anywhere outside the daemon.
func ReservedHealth(projectName, projectIP, tld string) Route {
	return Route{
		Hostname:    "_devm." + projectName + "." + tld,
		BackendHost: projectIP,
		BackendPort: DevmServePort,
		Project:     projectName,
	}
}

// ReservedFilestash builds the daemon-owned route that exposes
// the guest's filestash service at a stable Mac-side hostname. Same
// shape as ReservedHealth: the daemon installs it directly at
// startVM (ApplyReserved), the ProxyServer serves it to any
// browser reaching https://files.<project>.<tld>, TLS terminates with
// devm's browser CA. Recovered on daemon restart by recoverProjectState.
//
// tld is identity.Config.TLD ("test" for prod, "e2e.test" for the e2e
// slot).
func ReservedFilestash(projectName, projectIP, tld string) Route {
	return Route{
		Hostname:    "files." + projectName + "." + tld,
		BackendHost: projectIP,
		BackendPort: FilestashServePort,
		Project:     projectName,
	}
}

// ReservedPreview builds the daemon-owned route exposing the
// guest's devm-serve preview endpoint at preview.<project>.<tld>.
// Same shape as ReservedFilestash; it dials the same devm serve as
// ReservedHealth.
func ReservedPreview(projectName, projectIP, tld string) Route {
	return Route{
		Hostname:    "preview." + projectName + "." + tld,
		BackendHost: projectIP,
		BackendPort: DevmServePort,
		Project:     projectName,
	}
}

// IsReservedFilesHostname reports whether hostname is the reserved
// filestash-route name for projectID + tld. Used by Routes.Apply to
// reject a user's devm.yaml declaring a service at the reserved name
// — the filestash bundle owns it exclusively.
func IsReservedFilesHostname(hostname, projectID, tld string) bool {
	return hostname == "files."+projectID+"."+tld
}

// IsReservedPreviewHostname reports whether hostname is the reserved
// preview-route name for projectID + tld. Used by Routes.Apply to
// reject a devm.yaml declaring a service at the reserved name.
func IsReservedPreviewHostname(hostname, projectID, tld string) bool {
	return hostname == "preview."+projectID+"."+tld
}

// FormatReservedFilesCollisionError builds the user-facing error returned
// whenever a devm.yaml declares a service at the reserved
// files.<project>.<tld> hostname. The two sites that enforce the rule —
// Routes.Apply (daemon-side route-registration guard) and the host's
// RejectReservedHostname (`devm validate` and the start) — share
// this one phrasing so the error reads identically regardless of which
// gate caught it.
func FormatReservedFilesCollisionError(hostname string) error {
	return fmt.Errorf(
		"hostname %q is reserved for devm's bundled filestash service — "+
			"remove this entry from devm.yaml; the file browser is auto-served at https://%s",
		hostname, hostname,
	)
}

// FormatReservedPreviewCollisionError is the user-facing error returned
// whenever a devm.yaml declares a service at the reserved
// preview.<project>.<tld> hostname. Both the daemon-side guard
// (Routes.Apply) and the host's RejectReservedHostname share this
// phrasing.
func FormatReservedPreviewCollisionError(hostname string) error {
	return fmt.Errorf(
		"hostname %q is reserved for devm's bundled preview server — "+
			"remove this entry from devm.yaml; the preview surface is "+
			"auto-served at https://%s",
		hostname, hostname,
	)
}
