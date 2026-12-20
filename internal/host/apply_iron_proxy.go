package host

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/ironproxy"
	"github.com/mdubb86/devm/internal/schema"
)

// applyIronProxyRequest asks ProjectOps.applyIronProxy for a fresh
// iron-proxy config and process, which a reconcile does when it finds
// BucketEgressRestart changes (allow-list or secret-binding drift that
// does not touch the VM itself) and a start's adopt-in-place does too.
// The allowlist and secrets applied are derived from the config parsed
// from the project's approved snapshot.
type applyIronProxyRequest struct {
	Name string
	// MacCwd is the project's Mac-side working directory, where its
	// devm.yaml lives.
	MacCwd string
	// ProjectIP is the project's 127.42/16 loopback IP, which the
	// operator allocated. The call binds it and points the project's ingress at it.
	ProjectIP string
	// RecordOrigin is the origin a reconcile's live apply just set the
	// guest checkout to (reconcile.KindOriginChange's New). Once
	// iron-proxy runs with the approved origin, the baseline records it,
	// and until then the change stays pending. It is compared with the
	// approved origin, never trusted: one re-approved since that
	// reconcile is refused (*ConflictError) before anything changes, and
	// the next reconcile applies it. Adopt-in-place leaves it nil: its
	// provisioning sets the checkout's origin by comparing the
	// baseline's with the approved one, then records the baseline.
	RecordOrigin *string
}

// applyIronProxyResponse is the result of a successful apply:
// iron-proxy was given the approved config, spawned and proven ready
// (waitIronProxyReady).
type applyIronProxyResponse struct {
	// Revived is true when iron-proxy was not running before this call;
	// the spawn recovered it.
	Revived bool
	// Cfg is the approved config this call applied — what adopt-in-place
	// goes on to provision.
	Cfg schema.Config
	// SecretHashes are the hashes of the secret values iron-proxy was
	// given, which adopt-in-place records in the provisioned baseline.
	SecretHashes map[string]string
	// Warnings are failures the user fixes that did not fail the call.
	Warnings []string
}

// spawnIronProxyFn is the test-injection seam for SpawnIronProxy.
// Production code always uses SpawnIronProxy itself; tests substitute a
// stub so they don't have to exec the real (expensive) iron-proxy
// binary just to exercise applyIronProxy's control flow.
var spawnIronProxyFn = SpawnIronProxy

// secretHashesFromBindings returns a {Name: hex(sha256(Value))} map for
// the given resolved secret bindings — the one derivation of the hashes
// a baseline records.
//
// Empty / nil input yields nil so the map is trivially JSON-omitted.
func secretHashesFromBindings(bindings []SecretBinding) map[string]string {
	if len(bindings) == 0 {
		return nil
	}
	out := make(map[string]string, len(bindings))
	for _, b := range bindings {
		sum := sha256.Sum256([]byte(b.Value))
		out[b.Name] = hex.EncodeToString(sum[:])
	}
	return out
}

// updateSnapshotAfterSpawn folds the just-applied network block + secret
// bindings into the baseline's Cfg via mergeNetworkAndSecrets, sets
// SecretHashes and ProxyVersion (so a later STALE check can tell this
// proxy was spawned on the current devm build), and persists it.
// Advancing snap.Cfg here is what makes subsequent reconciles diff
// against the just-applied state instead of a stale baseline — without
// it, allow-list and !secret-ref removals are silently no-op'd on the
// next reconcile. baseline is the project's, read under its lock.
//
// origin, when not nil, is the approved git origin iron-proxy now
// scopes the url-less repo's credential to, and the baseline records
// it. nil keeps the baseline's: either nothing applied a new one, or
// the approved config has no url-less repo left (a restart applies that
// repo change), while the baseline's url-less repo still needs its
// origin for the heal.
func updateSnapshotAfterSpawn(
	cfg identity.Config,
	projectID string,
	baseline StateSnapshot,
	hashes map[string]string,
	appliedNetwork schema.Network,
	appliedSecrets []SecretBinding,
	origin *string,
) error {
	if origin != nil {
		baseline.Cfg.Files.Origin = origin
	}
	baseline.SecretHashes = hashes
	baseline.ProxyVersion = ironproxy.EmbeddedSha256()
	baseline.Cfg = mergeNetworkAndSecrets(baseline.Cfg, appliedNetwork, appliedSecrets)
	return WriteStateSnapshot(cfg, projectID, baseline)
}

// writeJSON writes body as JSON with 200 OK.
func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

// mergeNetworkAndSecrets returns snapCfg with Network set to the
// approved network block iron-proxy was just given (network.allow as
// declared, with its per-host secret scope) and secret refs in Env /
// Services[*].Env cleared when their referenced secret name is no
// longer in secrets. All other Cfg fields are preserved —
// apply-iron-proxy's scope is egress policy only. The hosts egress
// derives on top of network.allow (Docker Hub's, the repos') are not
// recorded: egressAllowlist derives them again wherever they are
// needed, and recording them would make the next reconcile list each
// as a network.allow removal.
//
// Secret refs: for each EnvValue whose Secret != nil, drop the ref
// (leaving a zero-value EnvValue) if the referenced name is not in
// secrets. A later live-bucket reconcile will surface the actual
// replacement (literal or removal), which mergeLiveApplied then
// applies. This keeps the snapshot from LYING about an active secret
// binding that's been removed.
func mergeNetworkAndSecrets(snapCfg schema.Config, network schema.Network, secrets []SecretBinding) schema.Config {
	snapCfg.Network = network

	// Set of currently-bound secret names.
	bound := make(map[string]struct{}, len(secrets))
	for _, s := range secrets {
		bound[s.Name] = struct{}{}
	}

	// Clear any secret refs no longer bound. Global Env.
	if len(snapCfg.Env) > 0 {
		newEnv := make(map[string]schema.EnvValue, len(snapCfg.Env))
		for k, v := range snapCfg.Env {
			if v.IsSecret() {
				if _, ok := bound[v.Secret.Name]; !ok {
					continue // drop the key — literal replacement (if any) surfaces via a subsequent Live reconcile
				}
			}
			newEnv[k] = v
		}
		snapCfg.Env = newEnv
	}

	// Per-service Env. Copy the services map before mutating so we don't
	// alias the input.
	if snapCfg.Services.Len() > 0 {
		newEntries := make(map[string]schema.Service, snapCfg.Services.Len())
		for name, svc := range snapCfg.Services.Entries {
			if len(svc.Env) > 0 {
				newSvcEnv := make(map[string]schema.EnvValue, len(svc.Env))
				for k, v := range svc.Env {
					if v.IsSecret() {
						if _, ok := bound[v.Secret.Name]; !ok {
							continue
						}
					}
					newSvcEnv[k] = v
				}
				svc.Env = newSvcEnv
			}
			newEntries[name] = svc
		}
		snapCfg.Services = schema.OrderedMap[schema.Service]{
			Entries: newEntries,
			Order:   append([]string(nil), snapCfg.Services.Order...),
		}
	}

	return snapCfg
}

// ApplyIronProxyDelayHook is the e2e-only file whose milliseconds
// applyIronProxy waits between stopping and spawning iron-proxy.
func ApplyIronProxyDelayHook(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "e2e-test-hooks", "apply-iron-proxy-delay-ms")
}
