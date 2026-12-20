package host

import (
	"context"
	"os"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/ironproxy"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// ComputeProxyHealth classifies a project's iron-proxy. Lock-free snapshot
// read used only to decide; the respawn re-validates under the per-project
// lock. MISSING when no live proxy or no config file; STALE when the live
// proxy was spawned from a version stamp that differs from the current
// embedded binary; else OK. NeedsSecrets when there is drift AND the
// project injects secrets — purely informational (healing itself doesn't
// depend on it; rebuildIronProxyConfig resolves secret values from the
// on-disk store regardless). proxy is consulted for the host's most
// recent rebind outcome (its guest-origin and ssh-jump listeners); nil
// is tolerated (some callers don't have a *ProxyServer in scope).
func ComputeProxyHealth(cfg identity.Config, sup *supervisor.Supervisor, proxy *ProxyServer, projectID string) wire.ProxyHealth {
	snap, needsSecrets, rebind := proxyHealthNotes(cfg, proxy, projectID)

	st := sup.Status(supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy})
	cfgPath, _ := IronProxyConfigPath(cfg, projectID)
	_, cfgErr := os.Stat(cfgPath)
	if !st.Present || !st.Running || cfgErr != nil {
		h := wire.ProxyHealth{Status: wire.ProxyMissing, NeedsSecrets: needsSecrets, Rebind: rebind}
		if clash, ok := ironProxyClashes.get(projectID); ok {
			h.PortClash = &clash
		}
		return h
	}
	if snap != nil && snap.ProxyVersion != "" && snap.ProxyVersion != ironproxy.EmbeddedSha256() {
		return wire.ProxyHealth{Status: wire.ProxyStale, NeedsSecrets: needsSecrets, Rebind: rebind}
	}
	return wire.ProxyHealth{Status: wire.ProxyOK, NeedsSecrets: false, Rebind: rebind}
}

// proxyHealthNotes reads what a ProxyHealth reports beside its status:
// whether projectID's last applied config (the snapshot, also returned)
// injects secrets, and the host's most recent rebind outcome (nil when
// none was attempted or proxy is nil). ComputeProxyHealth and
// markIronProxyDown both take these notes from it, so a row written the
// moment an iron-proxy goes down carries the same notes as the next
// computed one.
func proxyHealthNotes(cfg identity.Config, proxy *ProxyServer, projectID string) (*StateSnapshot, bool, *wire.RebindReport) {
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil {
		daemonlog.Errorf(daemonlog.WithProject(context.Background(), projectID), "host: proxy health for %s: %v (reporting no secrets needed)", projectID, err)
	}
	needsSecrets := false
	if snap != nil {
		needsSecrets = cfgHasSecretRefs(snap.Cfg)
	}
	var rebind *wire.RebindReport
	if proxy != nil {
		if s, ok := proxy.RebindStatus(projectID); ok {
			rebind = &wire.RebindReport{
				State:     s.State,
				Attempts:  s.Attempts,
				LastError: s.LastError,
			}
		}
	}
	return snap, needsSecrets, rebind
}

// cfgHasSecretRefs reports whether any env value (global or per-service) is
// a `!secret` reference — i.e. the project's iron-proxy injects
// host-scoped secret values.
func cfgHasSecretRefs(cfg schema.Config) bool {
	for _, v := range cfg.Env {
		if v.IsSecret() {
			return true
		}
	}
	for _, svc := range cfg.Services.Entries {
		for _, v := range svc.Env {
			if v.IsSecret() {
				return true
			}
		}
	}
	return false
}
