package orchestrator

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/maccheck"
)

// RunStatus collects read-only state for `devm status` for project
// vmName. ident is the daemon identity (prod vs. e2e) this status probe
// operates under. What the host knows (VM state, sessions, snapshots)
// comes from the daemon in one call; the Mac-side checks (DNS, CA
// trust, the daemon probe) run here. It reads nothing from the working
// copy beyond whether its four config files match the approval (the
// daemon's approve review): a guest can rewrite them, and
// nothing from an unapproved file is parsed or rendered here.
// cliFingerprint is the CLI's own compiled-in Fingerprint constant,
// threaded through so ProbeDaemon can report drift without
// orchestrator importing cmd/devm.
func RunStatus(ident identity.Config, vmName, repoRoot, cliFingerprint string) (StatusResult, error) {
	c := client.New(ident)
	host, err := c.ProjectStatus(context.Background(), &hostv1.ProjectStatusRequest{Project: vmName})
	if err != nil {
		return StatusResult{}, err
	}
	state := sandboxStateName(host.GetSandboxState())
	if host.SandboxStateError != nil {
		state = "unknown"
	}
	var sessions []Session
	for _, s := range host.GetSessions() {
		sessions = append(sessions, Session{PID: int(s.GetPid()), Comm: s.GetComm(), TTY: s.GetTty(), User: s.GetUser()})
	}
	res := StatusResult{
		HasProject:       true,
		Sandbox:          vmName,
		State:            state,
		StateError:       host.SandboxStateError,
		Sessions:         sessions,
		SessionsError:    host.SessionsError,
		Daemon:           ProbeDaemon(context.Background(), ident, cliFingerprint),
		TLD:              ident.TLD,
		Snapshots:        host.GetSnapshots(),
		SnapshotWarnings: host.GetSnapshotWarnings(),
	}

	// Routing status — query the daemon's /routes endpoint. Runs
	// unconditionally so users see it whenever they `devm status`. On
	// error we leave Routing zero-valued; the format layer renders that
	// as proxy-unreachable without breaking the rest of status.
	if routing, err := c.RoutingStatusFromDaemon(context.Background()); err == nil {
		res.Routing = routing
	}

	dnsCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := maccheck.CheckDNSHealth(dnsCtx, ident); err == nil {
		res.DNSHealthy = true
	} else {
		res.DNSHealthy = false
		res.DNSError = err.Error()
	}

	// CA trust state — read-only, no sudo.
	trusted, _ := maccheck.CheckCATrusted(ident)
	res.CATrusted = trusted

	// Approve-gate state — informational only, never blocks `devm
	// status`: a failure is reported in its place.
	approveCtx, approveCancel := context.WithTimeout(context.Background(), 2*time.Second)
	approveResp, approveErr := c.ApproveReview(approveCtx, vmName, repoRoot)
	approveCancel()
	if approveErr == nil {
		res.ApproveState = approveResp
	} else {
		res.ApproveError = approveErr.Error()
	}

	// Proxy health: every running project's proxy_listener_health from
	// /status/all, which holds only when both the host's probe of the
	// project's devm serve through softnet and the operator's check of
	// the browser :80/:443 pair pass. No running projects is vacuously
	// healthy: nothing to be unhealthy about.
	proxyCtx, proxyCancel := context.WithTimeout(context.Background(), 2*time.Second)
	rows, rowsErr := c.StatusAll(proxyCtx)
	proxyCancel()
	if rowsErr == nil {
		allHealthy := true
		var unhealthy []string
		for _, row := range rows {
			// Stopped/absent projects have nothing to probe; orphaned
			// rows carry no cache-backed listener signal at all (see
			// ProjectStatus.Orphaned).
			if !row.VMRunning || row.Orphaned {
				continue
			}
			if !row.ProxyListenerHealth {
				allHealthy = false
				unhealthy = append(unhealthy, row.Name)
			}
		}
		res.ProxyHealthy = allHealthy
		if !allHealthy {
			sort.Strings(unhealthy)
			res.ProxyError = fmt.Sprintf("proxy listener unhealthy for: %s", strings.Join(unhealthy, ", "))
		}

		// Mutagen health and the last start, this project only — the
		// mutagen monitor subscriber writes ProjectRow.MutagenHealth in
		// near-real-time (see mutagen_monitor.go), and /status/all is
		// already fetched above for the proxy aggregate, so reuse it
		// rather than a second round trip.
		for _, row := range rows {
			if row.Name == vmName {
				res.MutagenHealth = row.MutagenHealth
				res.LastStart = row.LastStart
				break
			}
		}
	} else {
		res.ProxyError = rowsErr.Error()
	}

	// Per-project iron-proxy verdict, via /handshake — read-only report.
	// Status never mutates: the daemon heals a dead iron-proxy itself, and
	// `devm reconcile` heals what it cannot. A
	// stopped (or absent) VM has no live proxy by design — reconcile's
	// KindIronProxyDown handler only fires for a running VM — so we
	// don't even ask, and res.ProxyHealth stays nil: the format layer
	// omits the iron-proxy line and the caller's exit-4 check
	// (res.ProxyHealth != nil && ...) never fires for a stopped project.
	if state == "running" {
		handshakeCtx, handshakeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		hs, hsErr := c.Handshake(handshakeCtx, vmName)
		handshakeCancel()
		if hsErr == nil {
			res.ProxyHealth = hs.Proxy
		}
		// hsErr != nil: daemon unreachable — res.ProxyHealth stays nil
		// and the format layer omits the iron-proxy line rather than
		// claiming a status we don't have.

		egCtx, egCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if eg, err := c.EgressStatus(egCtx, vmName); err != nil {
			log.Printf("status: egress status for %s failed: %v", vmName, err)
			msg := err.Error()
			res.EgressError = &msg
		} else {
			res.Egress = eg
		}
		egCancel()

		vmCtx, vmCancel := context.WithTimeout(context.Background(), 2*time.Second)
		vmResp, vmErr := c.VMStatus(vmCtx, vmName)
		vmCancel()
		if vmErr != nil {
			log.Printf("status: softnet drift check failed: %v", vmErr)
		} else {
			res.SoftnetDrift = softnetDriftInfo(vmResp.GetSoftnetDrift())
		}
	}

	return res, nil
}
