package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/ironproxy"
	"github.com/mdubb86/devm/internal/procid"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
)

// DiscoveredIronProxy is one running iron-proxy process the daemon has
// found on startup: the process, identified as ps listed it, and the
// project it serves. The config file path isn't stored here — it's
// derivable from ProjectID via IronProxyConfigPath, so we don't rely on
// parsing it out of `ps` output (paths under macOS's
// ~/Library/Application Support/ contain a space, and ps -axo command
// doesn't quote argv). The daemon reads that config file back at adopt
// time to rehydrate ironProxyState.
type DiscoveredIronProxy struct {
	Process   procid.Process
	ProjectID string
}

// listedIronProxy is one iron-proxy line of `ps` output.
type listedIronProxy struct {
	PID       int
	ProjectID string
	// Elapsed is how long the process had been running when ps listed
	// it.
	Elapsed time.Duration
}

// DiscoverIronProxies returns every running iron-proxy process whose
// binary path matches the one this daemon would launch, paired with
// its project id and the on-disk config file it was launched with.
//
// Spawned iron-proxies survive daemon death because SpawnIronProxy
// wraps them in the devm-setsid-shim, which starts iron-proxy in a
// new session detached from the daemon's process tree — see
// internal/setsidshim. Without re-attachment, a daemon restart would
// leave them running but unmanaged — stop/status would say "not
// present" while the process kept enforcing egress. Discovery on
// startup closes that gap.
//
// Matching is intentionally strict: the command must start with the
// canonical iron-proxy binary path. We never adopt unrelated processes.
func DiscoverIronProxies(ctx context.Context, cfg identity.Config) ([]DiscoveredIronProxy, error) {
	if err := cfg.EnsureRuntimeDir(); err != nil {
		return nil, fmt.Errorf("runtime dir: %w", err)
	}
	runDir := cfg.RuntimeDir()
	binary, err := ironproxy.Ensure(runDir)
	if err != nil {
		return nil, fmt.Errorf("locate iron-proxy: %w", err)
	}
	before := time.Now()
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,etime=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return identifyIronProxies(ctx, newestFirst(adoptableIronProxies(ctx, string(out), binary)), before, time.Now()), nil
}

// identifyIronProxies looks up each listed iron-proxy right after ps
// listed it (ps ran between before and after), keeping the order, so the adopt and stop
// that follow act on the process ps saw and never on one that took its
// PID since (procid.LookupListed). A process that has exited, or whose
// PID another process now holds, is logged and left out; a lookup that
// fails is logged as an error.
func identifyIronProxies(ctx context.Context, listed []listedIronProxy, before, after time.Time) []DiscoveredIronProxy {
	var out []DiscoveredIronProxy
	for _, l := range listed {
		ctx := daemonlog.WithProject(ctx, l.ProjectID)
		p, err := procid.LookupListed(l.PID, l.Elapsed, before, after)
		if errors.Is(err, procid.ErrGone) {
			daemonlog.Infof(ctx, "adopt: iron-proxy for %s exited after ps listed it: %v", l.ProjectID, err)
			continue
		}
		if err != nil {
			daemonlog.Errorf(ctx, "adopt: look up iron-proxy for %s (pid %d): %v; not adopted", l.ProjectID, l.PID, err)
			continue
		}
		out = append(out, DiscoveredIronProxy{Process: p, ProjectID: l.ProjectID})
	}
	return out
}

// AdoptIronProxies discovers running iron-proxies, registers each with
// the supervisor as adopted, and rehydrates ironProxyState from each
// process's on-disk config file so what reads it per project
// (ProjectOps.requireIronProxyState) keeps working across a daemon restart.
//
// The config file is the authoritative record of the ports iron-proxy
// bound at spawn time; without rehydration, ironProxyState is empty at
// daemon startup and a subsequent startVM would pick fresh ports
// while the running VM's dnsmasq still points at the old ones —
// silent DNS failure inside the guest.
//
// Best-effort per-process: a project whose config file is missing,
// unreadable, or malformed is adopted (so stopVM still finds it) but
// left out of ironProxyState. The bump-in-the-log is via the returned
// error only if the discovery step itself failed; a per-process
// rehydrate failure is logged as an error (adoptOneIronProxy) and the
// adoption carries on.
//
// Beyond rehydrating ironProxyState, each recovered project gets the
// address addresses names for it, and its routes rebuilt from the
// on-disk state snapshot (recoverProjectState) — all of that is
// in-memory-only and otherwise lost on daemon restart, breaking
// ingress/DNS for a VM that's still running under an orphaned
// iron-proxy. A project addresses names no address for gets neither.
// procs are the iron-proxies discovered running (DiscoverIronProxies).
// Every adopted project is picked up by the watchdog's synchronous
// warmup pass later in adopt (hostAdopter.adopt), populating the cache
// from ground truth before the HTTP server accepts its first request.
// That's why nothing here writes to the cache directly.
func AdoptIronProxies(ctx context.Context, cfg identity.Config, sup *supervisor.Supervisor, vms TartLister, routes *route.Routes, procs []DiscoveredIronProxy, addresses map[string]string) {
	// One tart listing decides orphanhood for the whole pass: a proxy
	// whose project has no VM at all — not even a stopped one — serves
	// nothing and never will (startVM spawns a fresh proxy), so it is
	// stopped instead of adopted. nil disables the check: with the VM
	// list unknowable, preserving is the fail-safe direction.
	var vmNames map[string]bool
	if listed, err := vms.List(ctx); err != nil {
		daemonlog.Errorf(ctx, "adopt: tart list: %v (orphan check disabled for this pass; all discovered proxies adopted)", err)
	} else {
		vmNames = make(map[string]bool, len(listed))
		for _, vm := range listed {
			vmNames[vm.Name] = true
		}
	}
	for _, p := range procs {
		ctx := daemonlog.WithProject(ctx, p.ProjectID)
		var ip *string
		if addr, ok := addresses[p.ProjectID]; ok {
			ip = &addr
		}
		adoptOneIronProxy(ctx, cfg, sup, routes, p, ip, vmNames)
	}
}

// newestFirst orders procs most recently started first, ties broken by
// the higher PID, so of two iron-proxies for one project the one
// adopted (and kept) is the newest: every spawn rewrites the project's
// config, so the newest is the one running on the ports it records.
func newestFirst(procs []listedIronProxy) []listedIronProxy {
	out := append([]listedIronProxy(nil), procs...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Elapsed != out[j].Elapsed {
			return out[i].Elapsed < out[j].Elapsed
		}
		return out[i].PID > out[j].PID
	})
	return out
}

// adoptOneIronProxy is AdoptIronProxies's per-process body, split out so
// it can be unit tested without shelling out to `ps` (DiscoverIronProxies).
// ip is the project's address, nil when the operator holds none.
//
// A failure to rehydrate ironProxyState from the on-disk config (file
// missing, unreadable, or malformed) is logged as an error, and
// execution still reaches recoverProjectState: it alone serves the
// project's policy socket after a daemon restart, so skipping it would
// leave a running adopted VM's egress fail-closed at 502 for good.
func adoptOneIronProxy(ctx context.Context, cfg identity.Config, sup *supervisor.Supervisor, routes *route.Routes, p DiscoveredIronProxy, ip *string, vmNames map[string]bool) {
	key := supervisor.Key{ProjectID: p.ProjectID, Role: supervisor.RoleProxy}
	pid := p.Process.PID()
	switch err := sup.Adopt(key, p.Process); {
	case errors.Is(err, supervisor.ErrPresent):
		// One iron-proxy per project: a second one runs on ports
		// nothing dials, and nothing would ever stop it.
		daemonlog.Errorf(ctx, "adopt: a second iron-proxy for %s (pid %d): %v", p.ProjectID, pid, err)
		daemonlog.Infof(ctx, "adopt: stopping duplicate iron-proxy for %s (pid %d)", p.ProjectID, pid)
		if err := supervisor.StopProcess(p.Process); err != nil {
			daemonlog.Errorf(ctx, "adopt: stop duplicate iron-proxy for %s (pid %d): %v", p.ProjectID, pid, err)
		}
		return
	case errors.Is(err, procid.ErrGone):
		daemonlog.Infof(ctx, "adopt: iron-proxy for %s (pid %d) exited before it was adopted", p.ProjectID, pid)
		return
	case err != nil:
		daemonlog.Errorf(ctx, "adopt: iron-proxy for %s (pid %d): %v; not adopted", p.ProjectID, pid, err)
		return
	}

	// Orphan GC: no VM for this project (vmNames non-nil ⇒ the listing
	// succeeded) means the proxy is a leftover from a torn-down project —
	// stop it and keep the daemon free of its state, rather than
	// preserving it forever and letting leftovers accumulate.
	if vmNames != nil && !vmNames[p.ProjectID] {
		daemonlog.Infof(ctx, "adopt: no VM for %s — stopping its orphaned iron-proxy (pid %d)", p.ProjectID, pid)
		if err := sup.Stop(ctx, key); err != nil {
			daemonlog.Errorf(ctx, "adopt: stop orphaned iron-proxy for %s: %v", p.ProjectID, err)
		}
		removePolicySockets(ctx, cfg, p.ProjectID)
		return
	}
	_, hadEntry := ironProxyState.get(p.ProjectID)
	info, err := ironProxyInfoForAdopted(cfg, p.ProjectID)
	if err != nil {
		daemonlog.Errorf(ctx, "adopt: rehydrate ports for %s: %v (ports were not recovered; policy is still served)", p.ProjectID, err)
	} else {
		ironProxyState.put(p.ProjectID, info)
	}
	recoverProjectState(ctx, cfg, routes, p.ProjectID, ip)
	if err != nil && !hadEntry {
		// recoverProjectState unconditionally seeds an ironProxyState
		// entry when a snapshot exists (so it has somewhere to merge the
		// project's address into) — with no prior entry and config-load
		// having failed, that can leave a bare zero-value entry with no
		// ProjectIP either. Downstream consumers treat any ironProxyState
		// entry as "this project has a live iron-proxy": a running one
		// would be reported unaddressed, so SetProjectAddress would push
		// a FORWARDING rule at HostLoopIP:0, and the iron-proxy watchdog
		// check would see ProxyMissing and try to kill+respawn a proxy
		// that's actually running fine. Strip the
		// entry back out unless adoption contributed something
		// (ProjectIP) worth keeping — restores the pre-adoption "no
		// entry on unreadable config" property while still letting
		// policy re-serve happen above.
		if after, ok := ironProxyState.get(p.ProjectID); ok && isZeroProjectInfo(after) {
			ironProxyState.del(p.ProjectID)
		}
	}
}

// policySocketForAdopted returns the unix socket path to serve an
// adopted project's TransformService on: the path RECORDED in
// iron-proxy's config (rehydrated into ironProxyState before
// recoverProjectState runs) — the one place the running proxy actually
// dials. Falls back to deriving the path only when the config couldn't
// be read; the true target is unknowable then and the derived path is
// the best remaining guess.
func policySocketForAdopted(cfg identity.Config, projectID string) (string, error) {
	if info, ok := ironProxyState.get(projectID); ok && info.PolicySocket != "" {
		return info.PolicySocket, nil
	}
	return IronPolicySocketPath(cfg, projectID)
}

// ironProxyInfoForAdopted reads back the ports iron-proxy was launched
// with from its on-disk config file at the path IronProxyConfigPath
// derives for projectID.
func ironProxyInfoForAdopted(cfg identity.Config, projectID string) (projectInfo, error) {
	path, err := IronProxyConfigPath(cfg, projectID)
	if err != nil {
		return projectInfo{}, err
	}
	return loadIronProxyInfoFromConfig(path)
}

// recoverProjectState rebuilds the parts of a recovered project's
// in-memory state that live outside ironProxyState's config-file
// rehydration: its address ip, the operator's, and the project's
// routes, recomputed from the applied config in the last-applied state
// snapshot. ip is nil when the operator holds no address for the
// project: its routes then wait for SetProjectAddress. It's split out
// of AdoptIronProxies's loop so it can be unit tested without shelling
// out to `ps` (DiscoverIronProxies).
//
// Best-effort: a missing/malformed snapshot leaves nothing to recover —
// the next provisioning `devm start` or `devm reconcile` re-populates
// both the live table and the snapshot.
func recoverProjectState(ctx context.Context, cfg identity.Config, routes *route.Routes, projectID string, ip *string) {
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		daemonlog.Errorf(ctx, "host: recover state of %s: %v (its policy socket and routes stay unserved)", projectID, err)
		return
	}
	if snap == nil {
		return
	}

	// Re-serve the policy socket for the adopted iron-proxy. The
	// allowlist lives only in daemon memory (the grpc transform consults
	// the PolicyAuthority per request), so until this runs the adopted
	// proxy fail-closes every guest request with a 502. Recomputed from
	// the snapshot with the same composition SpawnIronProxy's callers
	// use; a recompute failure keeps the socket unserved — 502
	// fail-closed — rather than serving a wrong allowlist.
	allowlist, err := egressAllowlist(snap.Cfg)
	if err != nil {
		daemonlog.Errorf(ctx, "policy: recover allowlist for %s: %v (egress stays fail-closed)", projectID, appliedConfigOriginError(err))
	} else if sockPath, err := policySocketForAdopted(cfg, projectID); err != nil {
		daemonlog.Errorf(ctx, "policy: socket path for %s: %v (egress stays fail-closed)", projectID, err)
	} else {
		policyAuthority.SetAllowlist(projectID, allowlist)
		policyAuthority.SetMode(projectID, ModeRestricted)
		if err := policyAuthority.EnsureServing(projectID, sockPath); err != nil {
			daemonlog.Errorf(ctx, "policy: serve for adopted %s: %v (egress stays fail-closed)", projectID, err)
		}
	}

	info, _ := ironProxyState.get(projectID)
	if ip != nil {
		info.ProjectIP = *ip
	}
	// MacPorts and the peers index both live only in daemon memory —
	// rehydrate them from the snapshot's schema.Config, so an adopted
	// project's softnet still sees the authorized Mac-side ports and
	// declared peers after a daemon restart, instead of silently
	// dropping those forwards until the next startVM.
	// proxy is nil here: adoption runs before the SSH-jump listener
	// rebind pass, so no live snapshot would carry non-zero jump /
	// bridge ports anyway. The post-rebind policy push lands them.
	info.MacPorts = macPortsForProject(snap.Cfg, projectID, nil)
	ironProxyState.put(projectID, info)
	peersState.setPeers(projectID, projectIDsFromPeerServices(snap.Cfg.PeerServices))

	if ip == nil {
		return
	}
	// After the address is set above: proxied routes dial it. proxy is
	// nil because the LAN listener is reconciled once adoption is done.
	if err := installProjectRoutes(ctx, cfg, routes, nil, projectID, *ip, snap.Cfg); err != nil {
		daemonlog.Errorf(ctx, "routes: recover the routes of %s: %v (continuing)", projectID, err)
	}
}

// installProjectRoutes installs projectID's user routes from its
// applied config c and its reserved routes, the proxied ones dialing
// ip, which ironProxyState already holds for it. It tries every route
// set and returns what failed. proxy is nil when no LAN listener runs
// yet.
//
// The reserved routes are the health route (_devm.<project>.<tld>),
// the filestash route (files.<project>.<tld>) and the preview route
// (preview.<project>.<tld>). Without them, an adopted project's
// _devm, files and preview hostnames answer 502 no-route through the
// browser proxy.
func installProjectRoutes(ctx context.Context, cfg identity.Config, routes *route.Routes, proxy *ProxyServer, projectID, ip string, c schema.Config) error {
	var errs []error
	if items := RoutesForConfig(c); len(items) > 0 {
		if err := applyProjectRoutes(ctx, routes, proxy, projectID, items); err != nil {
			errs = append(errs, fmt.Errorf("user routes: %w", err))
		}
	}
	for _, rt := range []route.Route{
		route.ReservedHealth(projectID, ip, cfg.TLD),
		route.ReservedFilestash(projectID, ip, cfg.TLD),
		route.ReservedPreview(projectID, ip, cfg.TLD),
	} {
		if err := routes.ApplyReserved(projectID, rt); err != nil {
			errs = append(errs, fmt.Errorf("reserved route %s: %w", rt.Hostname, err))
		}
	}
	return errors.Join(errs...)
}

// adoptableIronProxies is parseIronProxyProcesses, with each line it
// cannot adopt logged as an error.
func adoptableIronProxies(ctx context.Context, psOutput, ironProxyBinary string) []listedIronProxy {
	procs, bad := parseIronProxyProcesses(psOutput, ironProxyBinary)
	for _, err := range bad {
		daemonlog.Errorf(ctx, "iron-proxy adopt: %v; not adopted", err)
	}
	return procs
}

// parseIronProxyProcesses extracts iron-proxy entries from `ps -axo
// pid=,etime=,command=` output. Split out from DiscoverIronProxies so tests
// don't have to shell out.
//
// A line whose command is ironProxyBinary but which cannot be adopted (a
// PID or etime that does not parse, or no project id) is returned as an
// error naming the line, and never stops the other lines from being
// returned: one bad line must not leave every iron-proxy untracked.
func parseIronProxyProcesses(psOutput, ironProxyBinary string) ([]listedIronProxy, []error) {
	var out []listedIronProxy
	var bad []error
	for _, line := range strings.Split(psOutput, "\n") {
		at := strings.Index(line, ironProxyBinary)
		if at < 0 {
			continue
		}
		// The binary's path may hold spaces, so the fields before it
		// are found by its position: pid and etime, then the command.
		// More fields than that means another command that only names
		// the binary in its arguments.
		fields := strings.Fields(line[:at])
		if len(fields) > 2 {
			continue
		}
		if len(fields) < 2 {
			bad = append(bad, fmt.Errorf("ps line %q: want pid and etime before the command", line))
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			bad = append(bad, fmt.Errorf("ps line %q: pid: %w", line, err))
			continue
		}
		elapsed, err := parseEtime(fields[1])
		if err != nil {
			bad = append(bad, fmt.Errorf("ps line %q: %w", line, err))
			continue
		}
		projectID, ok := parseIronProxyProjectID(line[at:])
		if !ok {
			bad = append(bad, fmt.Errorf("ps line %q: no project id in its -config path", line))
			continue
		}
		out = append(out, listedIronProxy{
			PID:       pid,
			ProjectID: projectID,
			Elapsed:   elapsed,
		})
	}
	return out, bad
}

// parseEtime parses ps's etime, [[dd-]hh:]mm:ss.
func parseEtime(s string) (time.Duration, error) {
	var days int
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, fmt.Errorf("etime %q: %w", s, err)
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("etime %q: want [[dd-]hh:]mm:ss", s)
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, fmt.Errorf("etime %q: %w", s, err)
		}
		total = total*60 + n
	}
	return time.Duration(days)*24*time.Hour + time.Duration(total)*time.Second, nil
}

// parseIronProxyProjectID pulls the project id out of a command line
// like "/path/to/iron-proxy -config <runtime_dir>/iron-proxy/<id>.yaml".
// We anchor on "/iron-proxy/" and the ".yaml" suffix; the id is the
// basename component between them. Config paths under "Application
// Support" (with a space) can't be recovered from ps output because
// argv isn't quoted — but we don't need them, because the runtime dir
// is deterministic and IronProxyConfigPath rebuilds the path from the
// project id.
func parseIronProxyProjectID(command string) (string, bool) {
	const marker = "/iron-proxy/"
	idx := strings.LastIndex(command, marker)
	if idx < 0 {
		return "", false
	}
	rest := command[idx+len(marker):]
	yamlIdx := strings.Index(rest, ".yaml")
	if yamlIdx <= 0 {
		return "", false
	}
	projectID := rest[:yamlIdx]
	if strings.ContainsAny(projectID, " /\t") {
		return "", false
	}
	return projectID, true
}

// loadIronProxyInfoFromConfig reads the YAML iron-proxy was launched
// with and pulls back HTTPPort + HTTPSPort + DNSPort. Keys it does not
// read are ignored, so a config written by another devm build still
// loads.
func loadIronProxyInfoFromConfig(path string) (projectInfo, error) {
	blob, err := os.ReadFile(path)
	if err != nil {
		return projectInfo{}, fmt.Errorf("read %s: %w", path, err)
	}
	var raw struct {
		DNS struct {
			Listen string `yaml:"listen"`
		} `yaml:"dns"`
		Proxy struct {
			HTTPListen  string `yaml:"http_listen"`
			HTTPSListen string `yaml:"https_listen"`
		} `yaml:"proxy"`
		Transforms []struct {
			Name   string `yaml:"name"`
			Config struct {
				Target string `yaml:"target"`
			} `yaml:"config"`
		} `yaml:"transforms"`
	}
	if err := yaml.Unmarshal(blob, &raw); err != nil {
		return projectInfo{}, fmt.Errorf("parse %s: %w", path, err)
	}
	policySocket := ""
	for _, tr := range raw.Transforms {
		if tr.Name == "grpc" {
			policySocket = strings.TrimPrefix(tr.Config.Target, "unix://")
			break
		}
	}
	_, httpPort, err := splitHostPortInt(raw.Proxy.HTTPListen)
	if err != nil {
		return projectInfo{}, fmt.Errorf("proxy.http_listen: %w", err)
	}
	_, httpsPort, err := splitHostPortInt(raw.Proxy.HTTPSListen)
	if err != nil {
		return projectInfo{}, fmt.Errorf("proxy.https_listen: %w", err)
	}
	_, dnsPort, err := splitHostPortInt(raw.DNS.Listen)
	if err != nil {
		return projectInfo{}, fmt.Errorf("dns.listen: %w", err)
	}
	return projectInfo{
		HTTPPort:     httpPort,
		HTTPSPort:    httpsPort,
		DNSPort:      dnsPort,
		PolicySocket: policySocket,
	}, nil
}

func splitHostPortInt(hp string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("port not int: %w", err)
	}
	return host, port, nil
}
