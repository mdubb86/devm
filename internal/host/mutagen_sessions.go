package host

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/mdubb86/devm/internal/syncguard"
)

// RunScript runs a script inside the guest; see syncguard.RunScript.
type RunScript = syncguard.RunScript

// SessionRepoInfo carries the git provenance for one mirrored repo
// entity: the clone URL and the secret-store entry authenticating it.
// nil on a SessionEntity means the entity is a pure volume with no
// cold-start hydration.
type SessionRepoInfo struct {
	URL    string
	Secret string
}

// SessionEntity is one mirrored path — a repo or a volume — that gets
// its own mutagen sync session. MacMirrorPath is resolved by
// SetupVolumesPhase (BuildEntities doesn't know the project's runtime
// identity) and is populated in place as each entity is set up.
type SessionEntity struct {
	Label         string
	GuestPath     string
	MacMirrorPath string
	UserIgnore    []string
	Repo          *SessionRepoInfo

	// NoMirror marks a secondary repo declared without `volume: true`:
	// it gets a cold-start clone into the guest but no Mac mirror dir
	// and no mutagen sync session. Always false for the primary repo
	// and for volumes.<name> entries.
	NoMirror bool
}

// ExpectedSessionLabelsFromEntities returns the complete expected
// mutagen-session label set for a project with these entities:
// syncname.ConfigSyncLabel first (the project-level config-sync session is
// unconditionally expected while a project is running), then every
// !NoMirror entity's Label in the order the slice was built (matching
// BuildEntities). Callers seed cache.ExpectedSessionLabels with this
// list so the monitor can diff observed sessions against the expected
// set.
func ExpectedSessionLabelsFromEntities(entities []SessionEntity) []string {
	labels := []string{syncname.ConfigSyncLabel}
	for _, e := range entities {
		if !e.NoMirror {
			labels = append(labels, e.Label)
		}
	}
	return labels
}

// ConfigEntity is one repos: or volumes: entry of a config as devm
// places it: its label, its path in the guest, and whether it has a Mac
// mirror (and a mutagen session). It is the one enumeration every
// reader of a project's repos and volumes uses.
type ConfigEntity struct {
	Name      string // the repos: or volumes: key
	Repo      bool   // a repos: entry, not a volumes: one
	Label     string
	GuestPath string
	// Mirrored is false only for a secondary repo declared without
	// `volume: true`: the guest gets a clone but the Mac no mirror.
	Mirrored bool
}

// ConfigEntities enumerates cfg's repos (sorted by name) then its
// volumes (sorted by name). macCwd resolves the label of a primary repo
// with neither `url:` nor `label:` (its folder's name).
func ConfigEntities(cfg *schema.Config, macCwd string) []ConfigEntity {
	primaryName := schema.PrimaryRepoName(cfg.Repos)
	var out []ConfigEntity
	for _, name := range sortedKeys(cfg.Repos) {
		r := cfg.Repos[name]
		label := r.ResolveLabel(macCwd)
		out = append(out, ConfigEntity{
			Name:      name,
			Repo:      true,
			Label:     label,
			GuestPath: filepath.Join(schema.GuestHomeDir, label),
			Mirrored:  name == primaryName || (r.Volume != nil && *r.Volume),
		})
	}
	for _, name := range sortedKeys(cfg.Volumes) {
		v := cfg.Volumes[name]
		out = append(out, ConfigEntity{Name: name, Label: v.ResolveLabel(), GuestPath: v.Path, Mirrored: true})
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

// BuildEntities is cfg's ConfigEntities with what a session needs: each
// entity's ignores, and for a repo its clone URL and secret. A
// secondary repo without `volume: true` comes back with NoMirror set —
// it still gets cold-start cloned into the guest (by SetupReposPhase),
// but SetupVolumesPhase skips the Mac mirror dir and mutagen sync
// session for it. A URL-nil primary's clone URL is the git origin
// approved with the config (cfg.Files.Origin), never the folder's live
// one.
func BuildEntities(cfg *schema.Config, macCwd string) ([]SessionEntity, error) {
	primaryName := schema.PrimaryRepoName(cfg.Repos)
	var entities []SessionEntity
	for _, e := range ConfigEntities(cfg, macCwd) {
		if !e.Repo {
			entities = append(entities, SessionEntity{
				Label:      e.Label,
				GuestPath:  e.GuestPath,
				UserIgnore: cfg.Volumes[e.Name].Ignore,
			})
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
		entities = append(entities, SessionEntity{
			Label:      e.Label,
			GuestPath:  e.GuestPath,
			UserIgnore: r.Ignore,
			Repo:       &SessionRepoInfo{URL: url, Secret: r.Secret},
			NoMirror:   !e.Mirrored,
		})
	}
	return entities, nil
}

// ensureGuestDirScript builds the exec script that guarantees
// guestPath exists and is owned by devm: an `install -d` as root
// creates the full parent chain with devm ownership, then a `mkdir -p`
// as devm creates (or confirms) the leaf itself.
func ensureGuestDirScript(guestPath string) string {
	parent := filepath.Dir(guestPath)
	return fmt.Sprintf(
		"sudo install -d -o devm -g devm %s\nsudo -u devm mkdir -p %s\n",
		shellquote.Quote(parent),
		shellquote.Quote(guestPath),
	)
}

// cloneRepoInGuestFn is the test seam for CloneRepoInGuest — production
// always dispatches to CloneRepoInGuest itself.
var cloneRepoInGuestFn = CloneRepoInGuest

// coldStartCloneOnly handles a NoMirror entity: ensure the guest dir
// exists, then clone into it if it's empty, or set the origin of the
// repo already there when applied says it is stale. No Mac mirror dir,
// no guard check, no mutagen session — the guest clone is the entity's
// only state. Used by SetupReposPhase.
func coldStartCloneOnly(ctx context.Context, exec RunScript, e *SessionEntity, applied *AppliedRepos, guestCACertPath string) error {
	if _, stderr, exitCode, err := exec(ensureGuestDirScript(e.GuestPath)); err != nil {
		return fmt.Errorf("mutagen setup %s: ensure guest dir: %w", e.Label, err)
	} else if exitCode != 0 {
		return fmt.Errorf("mutagen setup %s: ensure guest dir: exit %d: %s", e.Label, exitCode, stderr)
	}

	guestEmpty, err := syncguard.GuestEmpty(exec, e.GuestPath)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: %w", e.Label, err)
	}
	if !guestEmpty {
		if !applied.originStale(e) {
			return nil
		}
		return setOriginInGuest(ctx, exec, e)
	}

	if err := cloneRepoInGuestFn(exec, CloneRequest{
		URL:             e.Repo.URL,
		SecretName:      e.Repo.Secret,
		GuestTargetPath: e.GuestPath,
		GuestCACertPath: guestCACertPath,
	}); err != nil {
		return fmt.Errorf("mutagen setup %s: %w", e.Label, err)
	}
	return nil
}

// setOriginInGuest points the origin remote of the repo already in the
// guest at the approved URL, so a repos.<name>.url change applies on a
// start without a re-clone, which would drop the guest's work. The host
// waits on the guest's git for at most guestScriptTimeout.
func setOriginInGuest(ctx context.Context, exec RunScript, e *SessionEntity) error {
	repo, url := shellquote.Quote(e.GuestPath), shellquote.Quote(e.Repo.URL)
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
		return fmt.Errorf("mutagen setup %s: set origin to %s: exit %d: %s", e.Label, e.Repo.URL, exitCode, strings.TrimSpace(stderr))
	}
	return nil
}

// guestScriptTimeout is the host's bound on each short script it runs
// in the guest and waits on while holding the project's lock: the repo
// check and setting a repo's origin. The guest runs them and is not
// trusted to return; a minute is far past what either takes on a
// healthy guest. A variable so tests can shorten it.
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
func runGuestBounded(ctx context.Context, exec RunScript, script string) (stdout, stderr string, exitCode int, err error) {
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

// waitForSync waits until label's sync session has filled the guest
// from the Mac mirror, no longer than ctx; the flush ends itself when
// the session stops making progress, or at its total cap
// (mutagen.CLI.Flush). SetupVolumesPhase has just created or
// resumed the session, so a paused one is an error.
func waitForSync(ctx context.Context, cli *mutagen.CLI, projectID, label string) error {
	res, err := FlushSession(ctx, cli, projectID, label)
	if err != nil {
		return fmt.Errorf("repo %s: wait for the sync from the mac mirror to fill the guest: %w", label, err)
	}
	if res == FlushResultPaused {
		return fmt.Errorf("mutagen setup %s: the sync session is paused, so the guest cannot be filled from the mac mirror", label)
	}
	return nil
}

// setOriginOnceSynced sets origin on mirrored repo e's checkout in the
// guest, which may still be filling from the Mac mirror: it waits for
// the sync first. The host never runs git in a mirror the guest writes.
func setOriginOnceSynced(ctx context.Context, cli *mutagen.CLI, projectID string, exec RunScript, e *SessionEntity) error {
	if err := waitForSync(ctx, cli, projectID, e.Label); err != nil {
		return err
	}
	return setOriginInGuest(ctx, exec, e)
}

// checkRepoInGuest checks that mirrored repo e, as the sync from the Mac
// mirror at macMirror left it in the guest, is a healthy git checkout:
// HEAD names a commit whose object is there. A corrupt mirror (a
// truncated .git, a missing HEAD object) fails here rather than
// silently becoming the guest's repo. The guest writes every byte of a
// mirror, so the check runs the guest's git in the guest; the Mac never
// reads the repo. The host waits on it for at most guestScriptTimeout
// (runGuestBounded).
func checkRepoInGuest(ctx context.Context, exec RunScript, e *SessionEntity, macMirror string) error {
	script := fmt.Sprintf("sudo -u devm env GIT_NO_LAZY_FETCH=1 git -C %s rev-parse --verify 'HEAD^{commit}' >/dev/null",
		shellquote.Quote(e.GuestPath))
	_, stderr, exitCode, err := runGuestBounded(ctx, exec, script)
	if err != nil {
		return fmt.Errorf("repo %s: check the synced repo in the guest: %w", e.Label, err)
	}
	stderr = strings.TrimSpace(stderr)
	switch {
	case exitCode == 0:
		return nil
	case gitFoundRepoBroken(exitCode, stderr):
		return fmt.Errorf(
			"repo %s: the checkout synced from the mac mirror at %s failed integrity check: "+
				"HEAD does not name a commit that is there (git: %s). The mirror may hold commits "+
				"that exist nowhere else, so do not delete it. To inspect it, copy it out of "+
				"devm's data directory and look at the copy's .git (HEAD, refs, objects); the "+
				"guest wrote those files, so treat the copy's config and hooks as untrusted",
			e.Label, macMirror, stderr,
		)
	default:
		return fmt.Errorf(
			"repo %s: could not run the check of the synced repo in the guest (exit %d: %s); "+
				"nothing was judged about the mirror at %s. Run the command again",
			e.Label, exitCode, stderr, macMirror,
		)
	}
}

// gitFoundRepoBroken reports whether the check's exit status and stderr
// are git's own refusal of the repo: git exits 128 on a fatal error and
// prefixes the message with "fatal:" ("Needed a single revision", "bad
// object HEAD", "not a git repository"). Anything else (tart failing to
// run the exec, sudo or env failing, git missing) is the check not
// running, not a verdict on the repo.
func gitFoundRepoBroken(exitCode int, stderr string) bool {
	if exitCode != 128 {
		return false
	}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "fatal: ") {
			return true
		}
	}
	return false
}

// checkRepoOnceSynced waits for the sync to fill the guest from the Mac
// mirror at macMirror, then checks the repo there (checkRepoInGuest).
func checkRepoOnceSynced(ctx context.Context, cli *mutagen.CLI, projectID string, exec RunScript, e *SessionEntity, macMirror string) error {
	if err := waitForSync(ctx, cli, projectID, e.Label); err != nil {
		return err
	}
	return checkRepoInGuest(ctx, exec, e, macMirror)
}

// cloneOneRepoIfEmpty runs a guest git clone for one mirrored repo
// entity iff both the Mac mirror and the guest side are currently
// empty. Otherwise, once the sync has filled the guest, it checks a
// repo that came from the mirror (checkRepoInGuest) and sets origin on
// the checkout there when applied says it is stale. A pure
// volume (Repo == nil) is a no-op. Used by SetupReposPhase for every
// entity that isn't NoMirror (NoMirror entities go through
// coldStartCloneOnly instead, since they have no Mac mirror side to
// scan).
func cloneOneRepoIfEmpty(ctx context.Context, cli *mutagen.CLI, cfg identity.Config, projectID string, e SessionEntity, applied *AppliedRepos, exec RunScript, guestCACertPath string) error {
	if e.Repo == nil {
		return nil
	}

	macMirror, _, err := ensureMirrorDir(cfg, projectID, e.Label)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: ensure mac mirror: %w", e.Label, err)
	}
	macEmpty, err := syncguard.MacEmpty(macMirror)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: %w", e.Label, err)
	}
	guestEmpty, err := syncguard.GuestEmpty(exec, e.GuestPath)
	if err != nil {
		return fmt.Errorf("mutagen setup %s: %w", e.Label, err)
	}
	if !macEmpty {
		if err := checkRepoOnceSynced(ctx, cli, projectID, exec, &e, macMirror); err != nil {
			return err
		}
		if !applied.originStale(&e) {
			return nil
		}
		return setOriginInGuest(ctx, exec, &e)
	}
	if !guestEmpty {
		if !applied.originStale(&e) {
			return nil
		}
		return setOriginOnceSynced(ctx, cli, projectID, exec, &e)
	}

	if err := cloneRepoInGuestFn(exec, CloneRequest{
		URL:             e.Repo.URL,
		SecretName:      e.Repo.Secret,
		GuestTargetPath: e.GuestPath,
		GuestCACertPath: guestCACertPath,
	}); err != nil {
		return fmt.Errorf("mutagen setup %s: %w", e.Label, err)
	}
	return nil
}

// AppliedRepos is the repo URLs a VM's baseline applied, keyed by guest
// path. A nil *AppliedRepos stands for a VM with no baseline.
type AppliedRepos struct {
	URLs map[string]string
}

// appliedRepos reads the repo URLs baseline applied, keyed by the guest
// path the approved config's entities use; nil without a baseline. A
// baseline with no approved origin does not say what URL its url-less
// repos applied, so they are left out: the start sets their origin.
// Leaving them out moves no other entity, whose URL is its `url:`.
func appliedRepos(baseline *StateSnapshot, macCwd string) (*AppliedRepos, error) {
	if baseline == nil {
		return nil, nil
	}
	applied := baseline.Cfg
	if applied.Files.Origin == nil {
		applied.Repos = maps.Clone(applied.Repos)
		maps.DeleteFunc(applied.Repos, func(_ string, r schema.RepoConfig) bool { return r.URL == nil })
	}
	entities, err := BuildEntities(&applied, macCwd)
	if err != nil {
		return nil, fmt.Errorf("the baseline's repos: %w", err)
	}
	urls := map[string]string{}
	for _, e := range entities {
		if e.Repo != nil {
			urls[e.GuestPath] = e.Repo.URL
		}
	}
	return &AppliedRepos{URLs: urls}, nil
}

// originStale reports whether the origin of e's existing checkout must
// be set to the approved URL. It must when devm has not applied e's
// URL to this VM: on a VM with no baseline, or for a repo the baseline
// does not list (added, or re-added over its kept mirror), the
// checkout came from a kept Mac mirror or an earlier clone, either of
// which may carry an older URL. Otherwise it must only when the
// approved URL differs from the one the baseline applied, so an
// unchanged URL leaves origin as the guest user set it.
func (a *AppliedRepos) originStale(e *SessionEntity) bool {
	if a == nil {
		return true
	}
	applied, ok := a.URLs[e.GuestPath]
	return !ok || applied != e.Repo.URL
}

// SetupReposPhase runs a cold-start git clone for each repo entity
// where the relevant sides are empty: a NoMirror entity clones iff the
// guest is empty; a mirrored repo entity clones iff both the Mac
// mirror and the guest are empty. A repo already there gets its origin
// set to the approved URL instead when AppliedRepos.originStale says
// so (applied is nil for a VM with no baseline); for a mirrored repo
// that waits until cli's sync session has filled the guest. A pure
// volume entity is a no-op. No session work happens here beyond that
// wait: the mutagen sessions SetupVolumesPhase already established
// pick up the new guest content on their own.
func SetupReposPhase(ctx context.Context, cli *mutagen.CLI, cfg identity.Config, projectID string, entities []SessionEntity, applied *AppliedRepos, exec RunScript, guestCACertPath string) error {
	for i := range entities {
		e := &entities[i]
		if e.Repo == nil {
			continue
		}
		if e.NoMirror {
			if err := coldStartCloneOnly(ctx, exec, e, applied, guestCACertPath); err != nil {
				return err
			}
		} else if err := cloneOneRepoIfEmpty(ctx, cli, cfg, projectID, *e, applied, exec, guestCACertPath); err != nil {
			return err
		}
	}
	return nil
}

// SetupVolumesPhase establishes a mutagen sync session for every
// entity (volumes and repos alike). Uniform per-entity code path;
// clone-if-empty for repos is handled separately by SetupReposPhase.
// It first retires the project's sessions an earlier devm made without
// labels (retireUnlabeledSessions), so each is created again, labelled,
// below. It ensures both sides' mirror dirs exist, verifies the in-sync
// guard before touching an existing target, then creates a fresh
// session or resumes a paused one. NoMirror entities are skipped
// entirely — they never get a Mac mirror dir or a mutagen session. The VM is left
// running on a guard rejection — the caller decides whether to
// surface it to the user and retry.
//
// macCwd is the project's Mac-side working directory. It is threaded
// through to SetupConfigSync as that session's alpha path (the source
// of devm.yaml / devm.me.yaml).
//
// Returns the complete expected mutagen-session label set for this
// project: syncname.ConfigSyncLabel first (the project's config-sync session is
// unconditionally expected while a project is running), followed by
// every !NoMirror entity's label in the deterministic order
// BuildEntities emits. Callers seed cache.ExpectedSessionLabels with
// this list so the monitor can diff observed sessions against the
// expected set.
func SetupVolumesPhase(
	ctx context.Context,
	cli *mutagen.CLI,
	cfg identity.Config,
	projectID string,
	macCwd string,
	entities []SessionEntity,
	exec RunScript,
) ([]string, error) {
	if err := retireUnlabeledSessions(ctx, cli, projectID, ExpectedSessionLabelsFromEntities(entities)); err != nil {
		return nil, err
	}
	for i := range entities {
		e := &entities[i]

		if e.NoMirror {
			continue
		}

		macMirror, _, err := ensureMirrorDir(cfg, projectID, e.Label)
		if err != nil {
			return nil, fmt.Errorf("mutagen setup %s: ensure mac mirror: %w", e.Label, err)
		}
		e.MacMirrorPath = macMirror

		if _, stderr, exitCode, err := exec(ensureGuestDirScript(e.GuestPath)); err != nil {
			return nil, fmt.Errorf("mutagen setup %s: ensure guest dir: %w", e.Label, err)
		} else if exitCode != 0 {
			return nil, fmt.Errorf("mutagen setup %s: ensure guest dir: exit %d: %s", e.Label, exitCode, stderr)
		}

		// Warm-attach branch: an existing session for this label already
		// exists in mutagen's state, so this label is not a first-time
		// setup — no guard check. Resume if paused (see contract 04 + 05
		// for the .Paused vs .Status semantics) and continue. Skipping
		// the guard here matters: between `devm stop` (pause) and
		// `devm start` (resume), transient content on either side can
		// nudge the entry counts out of alignment for the flush that
		// hasn't caught up yet — the guard is only there to protect a
		// FRESH session-create from silently destroying content, which
		// is not the situation on resume.
		existing, err := cli.FindSession(ctx, projectID, e.Label)
		if err != nil {
			return nil, fmt.Errorf("mutagen setup %s: list sessions: %w", e.Label, err)
		}
		if existing != nil {
			if existing.Paused {
				if err := cli.SyncResume(ctx, existing.ID); err != nil {
					return nil, fmt.Errorf("mutagen setup %s: resume session: %w", e.Label, err)
				}
			}
			continue
		}

		// Cold-start branch: no session exists yet for this label, so
		// the guard runs before mutagen touches the pair, against the
		// same ignore list the session is created with.
		sessionCfg := mutagen.ComposeConfig(e.UserIgnore)
		guard, err := syncguard.Check(macMirror, e.GuestPath, sessionCfg.Ignores, exec)
		if err != nil {
			return nil, fmt.Errorf("mutagen setup %s: %w", e.Label, err)
		}
		daemonlog.Infof(ctx, "mutagen: guard %s: mac=%d guest=%d hashed=%d conflicts=%d",
			e.Label, guard.MacEntries, guard.GuestEntries, guard.Hashed, len(guard.Conflicts))
		if !guard.OK() {
			daemonlog.Errorf(ctx, "mutagen: guard rejected %s: %s", e.Label, guard.Reason())
			return nil, fmt.Errorf("in-sync guard failed for %s: %s", e.Label, guard.Reason())
		}

		configPath := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), projectID, e.Label)
		if err := mutagen.WriteConfigFile(configPath, sessionCfg); err != nil {
			return nil, fmt.Errorf("mutagen setup %s: write session config: %w", e.Label, err)
		}

		beta := "devm@" + guesthost.For(projectID) + ":" + e.GuestPath
		if _, err := cli.SyncCreate(ctx, projectID, e.Label, macMirror, beta, configPath, nil); err != nil {
			return nil, fmt.Errorf("mutagen setup %s: create session: %w", e.Label, err)
		}
	}

	if err := SetupConfigSync(ctx, cli, cfg, projectID, macCwd); err != nil {
		return nil, fmt.Errorf("setup config sync: %w", err)
	}
	return ExpectedSessionLabelsFromEntities(entities), nil
}

// retireUnlabeledSessions ends (mutagen.CLI.RetireUnlabeled) every
// session that syncs with projectID's guest but carries no labels:
// sessions an earlier devm made, including the config session of before
// its rename (devm-config-<p>). configured is the start's session
// entities: a session is resumed and flushed first unless it is paused
// and syncs an entity that is not one of them, which is ended as it is.
// SetupVolumesPhase then creates each configured one again with labels.
// A session that cannot be resumed or flushed is left in place and
// stops the start (*mutagen.UnlabeledSessionError).
func retireUnlabeledSessions(ctx context.Context, cli *mutagen.CLI, projectID string, configured []string) error {
	all, err := cli.SyncList(ctx, "")
	if err != nil {
		return fmt.Errorf("mutagen setup %s: list sessions: %w", projectID, err)
	}
	for _, s := range mutagen.UnlabeledSessions(all, projectID) {
		entity := mutagen.UnlabeledEntity(s, projectID)
		isConfigured := entity != "" && slices.Contains(configured, entity)
		daemonlog.Infof(ctx, "mutagen setup %s: session %s (%s) carries no labels: ending it (configured=%v), to create it again with labels", projectID, s.Name, s.ID, isConfigured)
		if err := cli.RetireUnlabeled(ctx, s, isConfigured); err != nil {
			return fmt.Errorf("mutagen setup %s: %w", projectID, err)
		}
	}
	return nil
}

// unlabeledSessions lists projectID's sessions that carry no labels
// (mutagen.UnlabeledSessions): until its next start, those of a project
// that was running when devm was upgraded.
func unlabeledSessions(ctx context.Context, cli *mutagen.CLI, projectID string) ([]mutagen.SyncSession, error) {
	all, err := cli.SyncList(ctx, "")
	if err != nil {
		return nil, err
	}
	return mutagen.UnlabeledSessions(all, projectID), nil
}

// stopBudget bounds a whole StopPhase, and the flush a failed start
// runs before its teardown: every session's flush and pause together,
// so the time stopVM holds the project lock does not grow with the
// number of sessions. A stop flushes what changed since the last sync,
// usually seconds; fifteen minutes covers a large backlog, and is
// longer than one flush's stall timeout (mutagen.FlushStallTimeout), so
// a stalled session fails on its own before the budget ends the rest.
// A variable so tests can shorten it.
var stopBudget = 15 * time.Minute

// teardownBudget bounds a whole TeardownPhase: terminating every
// session, each of which may wait on the guest's agent. Termination
// takes seconds; ten minutes covers several sessions each at
// mutagen.SessionControlTimeout's worst case. A variable so tests can
// shorten it.
var teardownBudget = 10 * time.Minute

// StopPhase flushes and pauses every mutagen session of projectID,
// best-effort: a failure on one session is logged and does not block
// the others — mutagen's own journal handles a crash mid-flush on the
// next resume. That is its sessions labelled as projectID's and the
// unpaused ones an earlier devm made without labels (found by guest,
// unlabeledSessions): pausing keeps an unlabeled session's sync history
// for the next start, which resumes, flushes and replaces it. A paused
// unlabeled session is left as it is. vmRunning is whether the
// project's VM runs, as tart reports it: a VM that is not running (one
// stopped or crashed outside devm) has no guest to flush with, so its
// sessions are paused unflushed and that is logged as the expected case
// it is. A flush that fails on a running VM is an error. The whole phase
// ends at stopBudget, or with ctx.
func StopPhase(ctx context.Context, cli *mutagen.CLI, projectID string, vmRunning bool) error {
	ctx, cancel := context.WithTimeout(ctx, stopBudget)
	defer cancel()
	sessions, err := cli.SyncList(ctx, mutagen.ProjectSelector(projectID))
	if err != nil {
		return fmt.Errorf("mutagen stop %s: list sessions: %w", projectID, err)
	}
	unlabeled, err := unlabeledSessions(ctx, cli, projectID)
	if err != nil {
		return fmt.Errorf("mutagen stop %s: list sessions: %w", projectID, err)
	}
	for _, s := range unlabeled {
		if !s.Paused {
			sessions = append(sessions, s)
		}
	}
	if !vmRunning {
		daemonlog.Infof(ctx, "mutagen stop %s: the VM is not running, so its sessions are paused without a flush", projectID)
	}
	for _, s := range sessions {
		// Skip flush on an already-paused session — `mutagen sync flush`
		// errors "session is paused" and spams the daemon error log with
		// no upside (flush on a paused session couldn't do anything
		// anyway). Pinned in e2e/test_mutagen_contract_10.
		if vmRunning && !s.Paused {
			if err := cli.Flush(ctx, s); err != nil {
				daemonlog.Errorf(ctx, "mutagen stop %s: flush session %s: %v", projectID, s.Name, err)
			}
		}
		if err := cli.SyncPause(ctx, s.ID); err != nil {
			daemonlog.Errorf(ctx, "mutagen stop %s: pause session %s: %v", projectID, s.Name, err)
		}
	}
	return nil
}

// FlushAll blocks until every non-paused mutagen sync session labelled as
// projectID's has completed its current sync cycle. A start runs it
// (ProjectOps.flushProject) before prov.RunUser, to guarantee the
// workspace is hydrated (both directions) before provisioning reads
// from it.
//
// Fail-fast: returns the first non-nil flush error. Provisioning
// racing an unflushed entity would read a partial workspace anyway.
// Paused sessions are skipped (mirrors StopPhase's rationale: `mutagen sync
// flush` on a paused session errors "session is paused" with no upside).
// Each flush (mutagen.CLI.Flush) first reconnects its session and waits
// until it is synchronizing, and ends with ctx, or when its session
// stops making progress.
func FlushAll(ctx context.Context, cli *mutagen.CLI, projectID string) error {
	sessions, err := cli.SyncList(ctx, mutagen.ProjectSelector(projectID))
	if err != nil {
		return fmt.Errorf("mutagen flush %s: list sessions: %w", projectID, err)
	}
	for _, s := range sessions {
		if s.Paused {
			continue
		}
		if err := cli.Flush(ctx, s); err != nil {
			return fmt.Errorf("mutagen flush %s: flush %s: %w", projectID, s.Name, err)
		}
	}
	return nil
}

// FlushBeforeTeardown flushes every non-paused session of a failed
// start about to stop or tear down its VM, so guest writes reach the
// Mac first, unlabeled ones included. Unlike FlushAll it is
// best-effort: a failed flush does not stop the other sessions'
// flushes; every failure is returned, joined, once all have run. As in
// StopPhase, a VM that is not running (vmRunning, from tart) has no
// guest to flush with: nothing is flushed, and that is logged as the
// expected case it is. The whole flush ends at stopBudget, as a stop's
// does, or with ctx.
func FlushBeforeTeardown(ctx context.Context, cli *mutagen.CLI, projectID string, vmRunning bool) error {
	if !vmRunning {
		daemonlog.Infof(ctx, "mutagen flush %s: the VM is not running, so there is nothing to flush before the teardown", projectID)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stopBudget)
	defer cancel()
	sessions, err := cli.SyncList(ctx, mutagen.ProjectSelector(projectID))
	if err != nil {
		return fmt.Errorf("mutagen flush %s: list sessions: %w", projectID, err)
	}
	unlabeled, err := unlabeledSessions(ctx, cli, projectID)
	if err != nil {
		return fmt.Errorf("mutagen flush %s: list sessions: %w", projectID, err)
	}
	sessions = append(sessions, unlabeled...)
	var errs []error
	for _, s := range sessions {
		if s.Paused {
			continue
		}
		if err := cli.Flush(ctx, s); err != nil {
			errs = append(errs, fmt.Errorf("flush %s: %w", s.Name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("mutagen flush %s: %w", projectID, errors.Join(errs...))
	}
	return nil
}

// FlushResult says what FlushSession did with the session.
type FlushResult int

const (
	// FlushResultFlushed: the session completed a sync cycle in both
	// directions.
	FlushResultFlushed FlushResult = iota + 1
	// FlushResultPaused: the session is paused (its VM is stopped) and
	// was not flushed. StopPhase flushed it before pausing, so the Mac
	// mirror holds the guest's last state, and a Mac-side change syncs
	// when the next start resumes it.
	FlushResultPaused
)

// FlushSession blocks until the one sync session for projectID's entity
// label has completed a sync cycle in both directions, or reports
// FlushResultPaused without flushing when the session is paused. A
// missing session is a *MutagenSessionNotFoundError.
func FlushSession(ctx context.Context, cli *mutagen.CLI, projectID, label string) (FlushResult, error) {
	name := mutagen.SessionName(projectID, label)
	s, err := cli.FindSession(ctx, projectID, label)
	if err != nil {
		return 0, fmt.Errorf("mutagen flush %s: list sessions: %w", name, err)
	}
	if s == nil {
		return 0, &MutagenSessionNotFoundError{Name: name}
	}
	if s.Paused {
		return FlushResultPaused, nil
	}
	if err := cli.Flush(ctx, *s); err != nil {
		return 0, fmt.Errorf("mutagen flush %s: %w", name, err)
	}
	return FlushResultFlushed, nil
}

// MutagenSessionNotFoundError reports that the project has no mutagen
// sync session for the entity; Name is the session's name.
type MutagenSessionNotFoundError struct {
	Name string
}

func (e *MutagenSessionNotFoundError) Error() string {
	return fmt.Sprintf("mutagen flush %s: no such session", e.Name)
}

// TeardownPhase permanently terminates every mutagen session labelled as
// projectID's and removes the project's generated session config files.
// A failure on one session does not stop the rest: every session is
// attempted, and the returned *MutagenTeardownError names each one that
// may still exist. It ends the project's unlabeled sessions too. The
// whole phase ends at teardownBudget, or with ctx.
func TeardownPhase(ctx context.Context, cli *mutagen.CLI, cfg identity.Config, projectID string) error {
	if projectID == "" {
		return fmt.Errorf("mutagen teardown: empty project id")
	}
	ctx, cancel := context.WithTimeout(ctx, teardownBudget)
	defer cancel()
	te := &MutagenTeardownError{ProjectID: projectID}

	sessions, err := cli.SyncList(ctx, mutagen.ProjectSelector(projectID))
	if err != nil {
		te.Errs = append(te.Errs, fmt.Errorf("list sessions: %w", err))
	}
	unlabeled, err := unlabeledSessions(ctx, cli, projectID)
	if err != nil {
		te.Errs = append(te.Errs, fmt.Errorf("list unlabeled sessions: %w", err))
	}
	sessions = append(sessions, unlabeled...)
	for _, s := range sessions {
		if err := cli.SyncTerminate(ctx, s.ID); err != nil {
			te.Unterminated = append(te.Unterminated, s.Name)
			te.Errs = append(te.Errs, fmt.Errorf("terminate session %s: %w", s.Name, err))
		}
	}

	if err := os.RemoveAll(filepath.Join(mutagenSessionsDir(cfg), projectID)); err != nil {
		te.Errs = append(te.Errs, fmt.Errorf("remove session configs: %w", err))
	}

	if len(te.Errs) > 0 {
		return te
	}
	return nil
}

// MutagenTeardownError reports what TeardownPhase could not clean up.
// Unterminated lists the sessions that may still exist in the mutagen
// daemon; Errs holds every underlying failure, including ones (a failed
// list) that cannot be pinned to a session name.
type MutagenTeardownError struct {
	ProjectID    string
	Unterminated []string
	Errs         []error
}

func (e *MutagenTeardownError) Error() string {
	msgs := make([]string, len(e.Errs))
	for i, err := range e.Errs {
		msgs[i] = err.Error()
	}
	if len(e.Unterminated) == 0 {
		return fmt.Sprintf("mutagen teardown %s: %s", e.ProjectID, strings.Join(msgs, "; "))
	}
	return fmt.Sprintf("mutagen teardown %s: could not terminate session(s) %s: %s",
		e.ProjectID, strings.Join(e.Unterminated, ", "), strings.Join(msgs, "; "))
}

func (e *MutagenTeardownError) Unwrap() []error {
	return e.Errs
}
