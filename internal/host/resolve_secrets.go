package host

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/mdubb86/devm/internal/docker"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/secret"
)

// resolveSecretBindings gathers every `!secret <name>` ref from cfg
// (top-level env + per-service env, deduped) plus every repos entry's
// secret, looks each up in the on-disk secret store under
// "<project>/<name>", and attaches the injection-host scope: for env
// secrets, the hosts declared in network.allow; for repo secrets, the
// host of the repo's own clone URL — so a bare `repos.<name>.secret:`
// is sufficient, with no matching network.allow entry required.
// Returns the bindings a caller hands to iron-proxy. A secret with no
// host scope at all is still resolved and sent with empty Hosts
// (iron-proxy omits it — never injects).
//
// A repos entry with no url takes the project folder's git origin as
// approved with the config (cfg.Files.Origin), never the live one, which
// the guest can rewrite (repohelpers.ApprovedRepoURL).
//
// Lives in host because it reads the secret store: internal/secret is
// a host package, which the CLI side (orchestrator included) may not
// import.
func resolveSecretBindings(cfg schema.Config, backend secret.Backend) ([]SecretBinding, error) {
	seen := map[string]bool{}
	var names []string
	collect := func(env map[string]schema.EnvValue) {
		for _, v := range env {
			if v.Secret != nil && !seen[v.Secret.Name] {
				seen[v.Secret.Name] = true
				names = append(names, v.Secret.Name)
			}
		}
	}
	collect(cfg.Env)
	for _, svc := range cfg.Services.Entries {
		collect(svc.Env)
	}

	repoHostsBySecret, _, err := repoSecretHosts(cfg)
	if err != nil {
		return nil, err
	}
	for name := range repoHostsBySecret {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}

	sort.Strings(names)
	if len(names) == 0 {
		return nil, nil
	}

	hosts := cfg.Network.SecretHosts()
	for name, repoHosts := range repoHostsBySecret {
		hosts[name] = mergeSortedUnique(hosts[name], repoHosts)
	}

	var bindings []SecretBinding
	var missing []string
	for _, n := range names {
		v, err := backend.Get(cfg.Project.Name + "/" + n)
		if err != nil {
			missing = append(missing, n)
			continue
		}
		bindings = append(bindings, SecretBinding{Name: n, Value: v, Hosts: hosts[n]})
	}
	if len(missing) > 0 {
		return nil, &MissingSecretsError{Names: missing}
	}
	return bindings, nil
}

// MissingSecretsError names the `!secret` refs a config makes that the
// secret store holds no value for.
type MissingSecretsError struct {
	Names []string
}

func (e *MissingSecretsError) Error() string {
	return fmt.Sprintf("missing secrets: %v (set with `devm secret set <name>`)", e.Names)
}

// egressPolicy derives what c applies to the project's iron-proxy: the
// egress allowlist (network.allow, Docker Hub's hosts when docker is
// on, and the hosts its repos clone from) and the secret bindings, with
// values from the daemon's secret store. A nil-url repo's URL is the
// approved origin (RepoHosts).
func egressPolicy(ident identity.Config, c schema.Config) (allowlist []string, bindings []SecretBinding, err error) {
	bindings, err = resolveSecretBindings(c, secret.NewFileBackend(ident.SecretsDir()))
	if err != nil {
		return nil, nil, fmt.Errorf("resolve secrets: %w", err)
	}
	allowlist, err = egressAllowlist(c)
	if err != nil {
		return nil, nil, err
	}
	return allowlist, bindings, nil
}

// egressAllowlist is the egress allowlist c applies: network.allow,
// Docker Hub's hosts when docker is on, and the hosts its repos clone
// from. Every path that sets a project's policy allowlist derives it
// here: an iron-proxy spawn (egressPolicy), a live network.allow edit
// and a daemon restart's recovery.
func egressAllowlist(c schema.Config) ([]string, error) {
	repoHosts, err := RepoHosts(c)
	if err != nil {
		return nil, fmt.Errorf("resolve repo hosts: %w", err)
	}
	return AppendUniqueHosts(docker.EffectiveAllowlist(c), repoHosts), nil
}

// RepoHosts returns the sorted, de-duplicated hosts implied by cfg's
// `repos:` declarations — the egress-allowlist entries that clone
// needs beyond whatever network.allow already declares. A nil-url
// entry's URL is the approved origin, as in resolveSecretBindings.
func RepoHosts(cfg schema.Config) ([]string, error) {
	_, hosts, err := repoSecretHosts(cfg)
	return hosts, err
}

// repoSecretHosts walks cfg.Repos in sorted-key order and returns both
// the secret-name -> hosts map (for resolveSecretBindings' injection
// scope) and the flat, sorted, de-duplicated host list (for
// RepoHosts' egress scope). A repos entry with no secret (a public
// repo needing no injected credential) contributes to neither view.
func repoSecretHosts(cfg schema.Config) (map[string][]string, []string, error) {
	bySecret := map[string]map[string]bool{}
	seenHost := map[string]bool{}
	var hosts []string

	add := func(secretName, rawURL string) error {
		if secretName == "" || rawURL == "" {
			return nil
		}
		host, err := repoURLHost(rawURL)
		if err != nil {
			return err
		}
		if host == "" {
			// URL schemes with no authority component (file://, git://
			// with local path) never route through iron-proxy — nothing
			// to inject or allowlist for them.
			return nil
		}
		if bySecret[secretName] == nil {
			bySecret[secretName] = map[string]bool{}
		}
		bySecret[secretName][host] = true
		if !seenHost[host] {
			seenHost[host] = true
			hosts = append(hosts, host)
		}
		return nil
	}

	names := make([]string, 0, len(cfg.Repos))
	for name := range cfg.Repos {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		r := cfg.Repos[name]
		if r.Secret == "" {
			continue
		}
		rawURL := ""
		if r.URL != nil {
			rawURL = *r.URL
		} else {
			approved, err := repohelpers.ApprovedRepoURL(name, cfg.Files.Origin)
			if err != nil {
				return nil, nil, err
			}
			rawURL = approved
		}
		if err := add(r.Secret, rawURL); err != nil {
			return nil, nil, err
		}
	}

	out := make(map[string][]string, len(bySecret))
	for s, hostSet := range bySecret {
		list := make([]string, 0, len(hostSet))
		for h := range hostSet {
			list = append(list, h)
		}
		sort.Strings(list)
		out[s] = list
	}
	sort.Strings(hosts)
	return out, hosts, nil
}

// repoURLHost extracts the hostname from a git clone URL. Handles both
// standard URLs (https://host/org/repo.git, ssh://host/...) via
// url.Parse, and scp-like syntax (git@host:org/repo.git) which
// url.Parse rejects (the colon before any slash reads as an invalid
// scheme) via a manual fallback split.
func repoURLHost(rawURL string) (string, error) {
	if u, err := url.Parse(rawURL); err == nil {
		if u.Host == "" {
			// file:// (and similar host-less schemes) parse cleanly with
			// no Host — no host implied, not the scp-like fallback below.
			return "", nil
		}
		return u.Hostname(), nil
	}
	rest := rawURL
	if i := strings.Index(rest, "@"); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.Index(rest, ":"); i >= 0 && rest[:i] != "" {
		return rest[:i], nil
	}
	return "", fmt.Errorf("cannot determine host from repo url %q", rawURL)
}

// AppendUniqueHosts returns base with any of extra's entries not
// already present appended, in extra's order. Unlike
// mergeSortedUnique, it does not sort — callers merging repo hosts
// into an egress allowlist need the user-declared/Docker-Hub order
// EffectiveAllowlist already establishes preserved, not alphabetized.
func AppendUniqueHosts(base, extra []string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, h := range base {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range extra {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// mergeSortedUnique unions a and b into a sorted, de-duplicated slice.
func mergeSortedUnique(a, b []string) []string {
	if len(a) == 0 {
		out := append([]string{}, b...)
		sort.Strings(out)
		return out
	}
	if len(b) == 0 {
		out := append([]string{}, a...)
		sort.Strings(out)
		return out
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, h := range a {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range b {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}
