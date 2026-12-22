package host

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/shellquote"
)

// ConfigEntity is one repos: or volumes: entry of a config as devm
// places it: its path in the guest. It is the one enumeration every
// reader of a project's repos and volumes uses.
type ConfigEntity struct {
	Name      string // the repos: or volumes: key
	Repo      bool   // a repos: entry, not a volumes: one
	GuestPath string
}

// ConfigEntities enumerates cfg's repos (sorted by name) then its
// volumes (sorted by name). macCwd resolves the guest path of a primary
// repo with neither `url:` nor `label:` (its folder's name).
func ConfigEntities(cfg *schema.Config, macCwd string) []ConfigEntity {
	var out []ConfigEntity
	for _, name := range sortedKeys(cfg.Repos) {
		out = append(out, ConfigEntity{Name: name, Repo: true, GuestPath: cfg.VolumeGuestPath(name, macCwd)})
	}
	for _, name := range sortedKeys(cfg.Volumes) {
		out = append(out, ConfigEntity{Name: name, GuestPath: cfg.VolumeGuestPath(name, macCwd)})
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// RepoEntity is one repos: entry with what cloning it into the guest
// needs: where it goes, its clone URL and the secret-store entry
// authenticating it.
type RepoEntity struct {
	Name      string // the repos: key
	Label     string // its guest directory's name, which errors name it by
	GuestPath string
	URL       string
	Secret    string
}

// RepoEntities is the repos of cfg's ConfigEntities, in that order,
// with their clone URL and secret. A URL-nil primary's clone URL is the
// git origin approved with the config (cfg.Files.Origin), never the
// folder's live one.
func RepoEntities(cfg *schema.Config, macCwd string) ([]RepoEntity, error) {
	primaryName := schema.PrimaryRepoName(cfg.Repos)
	var repos []RepoEntity
	for _, e := range ConfigEntities(cfg, macCwd) {
		if !e.Repo {
			continue
		}
		r := cfg.Repos[e.Name]
		url := ""
		if r.URL != nil {
			url = *r.URL
		} else if e.Name == primaryName {
			approved, err := repohelpers.ApprovedRepoURL(e.Name, cfg.Files.Origin)
			if err != nil {
				return nil, err
			}
			url = approved
		}
		repos = append(repos, RepoEntity{
			Name:      e.Name,
			Label:     r.ResolveLabel(macCwd),
			GuestPath: e.GuestPath,
			URL:       url,
			Secret:    r.Secret,
		})
	}
	return repos, nil
}

// setOriginInGuest points the origin remote of the repo already in the
// guest at the approved URL, so a repos.<name>.url change applies on a
// start without a re-clone, which would drop the guest's work. The host
// waits on the guest's git for at most guestScriptTimeout.
func setOriginInGuest(ctx context.Context, exec guestexec.RunScript, e *RepoEntity) error {
	repo, url := shellquote.Quote(e.GuestPath), shellquote.Quote(e.URL)
	script := fmt.Sprintf(`sudo -u devm bash -c %s`, shellquote.Quote(fmt.Sprintf(`set -e
if git -C %s remote get-url origin >/dev/null 2>&1; then
  git -C %s remote set-url origin %s
else
  git -C %s remote add origin %s
fi
`, repo, repo, url, repo, url)))
	_, stderr, exitCode, err := runGuestBounded(ctx, exec, script)
	if err != nil {
		return fmt.Errorf("repo %s: set origin in the guest: %w", e.Label, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("repo %s: set origin to %s: exit %d: %s", e.Label, e.URL, exitCode, strings.TrimSpace(stderr))
	}
	return nil
}

// guestScriptTimeout is the host's bound on each short script it runs
// in the guest and waits on while holding the project's lock: checking
// whether a repo's volume is empty and setting a repo's origin. The
// guest runs them and is not trusted to return; a minute is far past
// what either takes on a healthy guest. A variable so tests can shorten
// it.
var guestScriptTimeout = 60 * time.Second

// GuestScriptTimeoutError is a guest script the host stopped waiting on
// at guestScriptTimeout.
type GuestScriptTimeoutError struct {
	Timeout time.Duration
}

func (e *GuestScriptTimeoutError) Error() string {
	return fmt.Sprintf("the guest did not finish within %s", e.Timeout)
}

// runGuestBounded runs script through exec and waits at most
// guestScriptTimeout for it, and no longer than ctx. A guest exec left
// running is ended with the request whose context it was given.
func runGuestBounded(ctx context.Context, exec guestexec.RunScript, script string) (stdout, stderr string, exitCode int, err error) {
	type result struct {
		stdout, stderr string
		exitCode       int
		err            error
	}
	timeout := guestScriptTimeout
	done := make(chan result, 1)
	go func() {
		stdout, stderr, exitCode, err := exec(script)
		done <- result{stdout, stderr, exitCode, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.stdout, r.stderr, r.exitCode, r.err
	case <-timer.C:
		return "", "", 0, &GuestScriptTimeoutError{Timeout: timeout}
	case <-ctx.Done():
		return "", "", 0, ctx.Err()
	}
}

// AppliedRepos is the repo URLs a VM's baseline applied, keyed by guest
// path. A nil *AppliedRepos stands for a VM with no baseline.
type AppliedRepos struct {
	URLs map[string]string
}

// appliedRepos reads the repo URLs baseline applied, keyed by the guest
// path the approved config's repos use; nil without a baseline. A
// baseline with no approved origin does not say what URL its url-less
// repos applied, so they are left out: the start sets their origin.
// Leaving them out moves no other repo, whose URL is its `url:`.
func appliedRepos(baseline *StateSnapshot, macCwd string) (*AppliedRepos, error) {
	if baseline == nil {
		return nil, nil
	}
	applied := baseline.Cfg
	if applied.Files.Origin == nil {
		applied.Repos = maps.Clone(applied.Repos)
		maps.DeleteFunc(applied.Repos, func(_ string, r schema.RepoConfig) bool { return r.URL == nil })
	}
	repos, err := RepoEntities(&applied, macCwd)
	if err != nil {
		return nil, fmt.Errorf("the baseline's repos: %w", err)
	}
	urls := map[string]string{}
	for _, e := range repos {
		urls[e.GuestPath] = e.URL
	}
	return &AppliedRepos{URLs: urls}, nil
}

// originStale reports whether the origin of e's existing checkout must
// be set to the approved URL. It must when devm has not applied e's
// URL to this VM: on a VM with no baseline, or for a repo the baseline
// does not list (added, or re-added over its kept volume), the
// checkout came from a kept volume or an earlier clone, either of
// which may carry an older URL. Otherwise it must only when the
// approved URL differs from the one the baseline applied, so an
// unchanged URL leaves origin as the guest user set it.
func (a *AppliedRepos) originStale(e *RepoEntity) bool {
	if a == nil {
		return true
	}
	applied, ok := a.URLs[e.GuestPath]
	return !ok || applied != e.URL
}
