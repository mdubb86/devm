package reconcile

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/schema"
)

// Bucket categorises how invasive a change is to apply.
type Bucket int

const (
	BucketLive Bucket = iota // applicable to a running sandbox without ending sessions
	// BucketRestartVM — requires VM stop + cold start, no teardown; the
	// provisioner re-establishes the change on the next boot. Used by
	// memory/CPU overrides and repo URL/secret mutations.
	BucketRestartVM
	BucketTeardownVM // requires VM delete + cold start (volumes/install rerun)
	// BucketEgressRestart — regenerate iron-proxy config and respawn.
	// Covers secret rotations (secret values + host bindings live in
	// iron-proxy's YAML + process env, so a fresh spawn is required) and
	// synthetic KindIronProxyDown from the watchdog. Allowlist edits do NOT
	// live here: KindNetworkAdd/Remove are BucketLive and dispatch in-process
	// through applyNetworkChange → AllowlistSetter.SetAllowlist → (in daemon)
	// policyAuthority.Set + snapshot update. No iron-proxy touch.
	BucketEgressRestart
)

func (b Bucket) String() string {
	switch b {
	case BucketLive:
		return "live"
	case BucketRestartVM:
		return "restart"
	case BucketTeardownVM:
		return "teardown"
	case BucketEgressRestart:
		return "egress-restart"
	}
	return "unknown"
}

// Op categorizes a per-field diff entry (KindRepoChange, KindVolumeChange)
// as an add of a whole map entry, a remove of a whole map entry, or a
// mutation of one field on an entry present in both old and new.
type Op int

const (
	OpAdd Op = iota
	OpRemove
	OpMutate
)

func (o Op) String() string {
	switch o {
	case OpAdd:
		return "add"
	case OpRemove:
		return "remove"
	case OpMutate:
		return "mutate"
	}
	return "unknown"
}

// RepoOp and VolumeOp name Op at the call sites that produce
// KindRepoChange / KindVolumeChange entries; both share Op's
// OpAdd/OpRemove/OpMutate values.
type RepoOp = Op
type VolumeOp = Op

// ChangeKind enumerates every kind of difference the diff machinery detects.
type ChangeKind int

const (
	KindPortAdd ChangeKind = iota
	KindPortRemove
	KindPortChange
	KindNetworkAdd
	KindNetworkRemove
	KindEnvAdd
	KindEnvRemove
	KindEnvChange
	// KindPackageAdd / KindPackageRemove fire once per apt package
	// present in exactly one of old/new `packages:` (set semantics —
	// reordering the list is a no-op). Key = package name. BucketLive:
	// a running VM converges via apt in a transient egress window; a
	// stopped VM converges in the next boot's open window.
	KindPackageAdd
	KindPackageRemove
	KindImageChange
	KindIdentityChange
	// KindDockerEnabledChange fires when the docker feature flips on or
	// off: an Enabled true↔false transition or a `docker:` block
	// appearing/disappearing while Enabled would differ. Bucket:
	// BucketTeardownVM — the docker install path is FirstBoot-gated,
	// so flipping the toggle only takes effect on a fresh VM.
	KindDockerEnabledChange
	// KindDockerBuildCacheChange fires when docker.buildCache's pointer
	// contents differ (nil↔non-nil, or two different strings). Bucket:
	// BucketRestartVM.
	KindDockerBuildCacheChange
	// KindSwapChange fires when cfg.Swap's pointer contents differ.
	// Bucket: BucketRestartVM.
	KindSwapChange
	// KindSnapshotEntryAdd fires when a snapshots.<name> entry is
	// present in new but not old. Key = entry name. Bucket:
	// BucketRestartVM — the guest cron that drives scheduled snapshots
	// and the systemd units that honor on_stop/on_teardown are wired
	// up on VM boot, so a new entry only takes effect on the next
	// cold start.
	KindSnapshotEntryAdd
	// KindSnapshotEntryRemove fires when a snapshots.<name> entry is
	// present in old but not new. Key = entry name. Bucket:
	// BucketRestartVM, same reason as the add kind.
	KindSnapshotEntryRemove
	// KindSnapshotEntryChange fires when a snapshots.<name> entry is
	// present in both old and new with any of its fields (cron, keep,
	// on_stop, on_teardown, timeout) different. One change per entry,
	// not per field — the bucket is the same regardless of which
	// field moved. Key = entry name. Bucket: BucketRestartVM.
	KindSnapshotEntryChange
	// KindCronAdd / KindCronRemove / KindCronChange fire when a cron:
	// entry (devm.sh function -> schedule) is added, removed, or has
	// its schedule changed. Key = function name; Old/New hold the
	// schedule. Bucket: BucketLive — the bundle carries the timer
	// units and install.sh restarts them on a running VM.
	KindCronAdd
	KindCronRemove
	KindCronChange
	KindDiskChange
	KindMemoryChange
	KindCpuChange
	KindTemplateChange
	KindPathChange
	KindServiceExecChange
	KindServiceRestartChange
	KindServiceAfterChange
	KindServiceWorkdirChange
	KindServiceUserChange
	KindServiceSystemdOverrideChange
	KindServiceHostnameChange
	KindServiceDirectChange
	// KindSecret* — value-drift of a `!secret NAME` reference (same
	// declaration, different keychain value). Env-diff already covers
	// reference syntax changes; these track the resolved values.
	KindSecretAdd
	KindSecretRemove
	KindSecretChange
	// KindIronProxyDown is a synthetic change: not produced by diffing
	// old vs new config, but emitted by the reconcile handler when a
	// running VM's iron-proxy is missing or stale (see
	// host.ComputeProxyHealth). Carries no config drift of its
	// own — it exists purely to route through the same
	// BucketEgressRestart / AppliedIronProxy path that respawns
	// iron-proxy.
	KindIronProxyDown
	// KindVolumeChange fires when the top-level `volumes:` map differs
	// between old and new config. One Change per changed volume per
	// field: Op=OpAdd/OpRemove for whole-entry add/remove (Key=volume
	// name, Old/New=guest path), Op=OpMutate per changed field on a
	// volume present in both (Field="path"/"label"/"ignore").
	// Bucket: BucketLive — volumes hydrate via mutagen sync against an
	// already-provisioned guest directory, no VM cycle needed.
	KindVolumeChange
	// KindRepoChange fires when Config.Repos differs between old and
	// new config. One Change per changed repo entry per field:
	// Op=OpAdd/OpRemove for whole-entry add/remove (Key=repo name),
	// Op=OpMutate per changed field on a repo present in both
	// (Field="URL"/"Secret"/"Label"/"Volume"/"Primary"/"Ignore").
	// Bucket: BucketRestartVM for URL/Secret (iron-proxy clones the
	// repo at VM boot using these values); BucketLive for every other
	// field (label/ignore/volume/primary only affect the mutagen
	// session, not the clone). See Change.Bucket().
	KindRepoChange
	// KindCommandsChange fires when a repo's `commands:` list differs
	// between old and new config. One Change per added/removed function
	// name: Op=OpAdd/OpRemove (Repo=repo name, Key=function name).
	// Bucket: BucketLive — the manifest that carries `run <name>`
	// dispatch data is rebuilt and piped into the guest on every live
	// bundle rebuild (same path env/path changes already use), no VM
	// cycle needed.
	KindCommandsChange
	// KindBundleRefresh is a synthetic change: emitted when the stored
	// snapshot's BundleFingerprint differs from the daemon's current
	// Build.Fingerprint. Signals that the guest is executing bundle
	// bytes (devm, env template, commands manifest) from an
	// earlier daemon build and routes through the same live bundle-pipe
	// path a config-derived change would take.
	KindBundleRefresh
	// KindGuestGateChange fires once per guest: gate (Key = "propose" or
	// "passthrough") whose effective value differs. Nothing runs in the
	// guest: the daemon's guest-request gates read the applied config,
	// so recording the change in the snapshot is the whole apply.
	KindGuestGateChange
	// KindScriptAdd / KindScriptRemove / KindScriptChange fire when the
	// bytes of devm.sh or devm.me.sh (Config.Files) differ, whether or not
	// any function name changed. Key = the file name. Bucket: BucketLive —
	// the bundle carries both scripts to /opt/devm, where the snapshot
	// hooks source them; install() and startup() are not re-run.
	KindScriptAdd
	KindScriptRemove
	KindScriptChange
	// KindOriginChange fires once per `repos:` entry with no `url:` in
	// old when the approved git origin (Files.Origin) differs from the
	// one old applied and new approves one. Key = repo name; Old/New =
	// the origins ("" for none); RepoBefore = old's entry, whose checkout
	// the guest has. Bucket: BucketLive — the guest checkout's origin is
	// set in place, and on a running VM the reconcile handler also hands
	// it to the iron-proxy respawn, which scopes the repo's credential
	// to the new host and only then records the origin in the baseline.
	KindOriginChange

	// kindCount marks the end of the kinds and must stay the last entry;
	// add new kinds directly above it.
	kindCount
)

// AllKinds lists every ChangeKind. It exists so tests in other packages
// can assert that each kind is handled by their per-kind switches.
func AllKinds() []ChangeKind {
	kinds := make([]ChangeKind, 0, int(kindCount))
	for k := ChangeKind(0); k < kindCount; k++ {
		kinds = append(kinds, k)
	}
	return kinds
}

// changeBucket is the single source of truth that maps each ChangeKind
// to its bucket. Bucket() and the diff/bucket table in the design spec
// both reference this map.
var changeBucket = map[ChangeKind]Bucket{
	KindPortAdd:       BucketLive,
	KindPortRemove:    BucketLive,
	KindPortChange:    BucketLive,
	KindNetworkAdd:    BucketLive,
	KindNetworkRemove: BucketLive,
	// Env changes are applied by rewriting the unit file and restarting
	// the service via tart exec — no VM recreate needed.
	KindEnvAdd:    BucketLive,
	KindEnvRemove: BucketLive,
	KindEnvChange: BucketLive,
	// apt is idempotent and declarative — package changes converge on a
	// live VM.
	KindPackageAdd:     BucketLive,
	KindPackageRemove:  BucketLive,
	KindImageChange:    BucketTeardownVM,
	KindIdentityChange: BucketTeardownVM,
	// Docker enable/disable rides the FirstBoot-gated install path, so
	// toggling it only sticks on a fresh VM — teardown required.
	KindDockerEnabledChange: BucketTeardownVM,
	// buildCache and swap are plain sizing directives — a cold-restart
	// re-applies them without wiping the VM.
	KindDockerBuildCacheChange: BucketRestartVM,
	KindSwapChange:             BucketRestartVM,
	// Snapshot entry wiring (cron, hook timing, timeout) is set up on
	// VM boot by the provisioner, so any shape change needs a cold
	// start to take effect.
	KindSnapshotEntryAdd:    BucketRestartVM,
	KindSnapshotEntryRemove: BucketRestartVM,
	KindSnapshotEntryChange: BucketRestartVM,
	// Cron timers ship in the provisioning bundle; re-running install.sh
	// in the live guest converges them.
	KindCronAdd:    BucketLive,
	KindCronRemove: BucketLive,
	KindCronChange: BucketLive,
	// Disk size is baked at clone / `tart set` time; grow-only, so a
	// change recreates from base and re-applies the new size.
	KindDiskChange: BucketTeardownVM,
	// Memory and Cpu are boot params applied via `tart set` on the
	// stopped VM — no full recreate required.
	KindMemoryChange:   BucketRestartVM,
	KindCpuChange:      BucketRestartVM,
	KindTemplateChange: BucketLive,
	// Path is materialized in /etc/environment (same fan-out as Env) — live.
	KindPathChange: BucketLive,
	// Service unit changes: re-render unit, daemon-reload, restart unit
	// via tart exec — no VM recreate needed.
	KindServiceExecChange:            BucketLive,
	KindServiceRestartChange:         BucketLive,
	KindServiceAfterChange:           BucketLive,
	KindServiceWorkdirChange:         BucketLive,
	KindServiceUserChange:            BucketLive,
	KindServiceSystemdOverrideChange: BucketLive,
	// Hostname: re-push routes to the daemon's guest-origin listener — live.
	KindServiceHostnameChange: BucketLive,
	// Direct: re-push routes (DNS), re-push the softnet expose map and
	// direct-host DNS set — live.
	KindServiceDirectChange: BucketLive,
	// Secrets: iron-proxy config carries resolved values; a rotation
	// requires regenerating that config and respawning iron-proxy.
	KindSecretAdd:    BucketEgressRestart,
	KindSecretRemove: BucketEgressRestart,
	KindSecretChange: BucketEgressRestart,
	// Synthetic heal signal — same bucket as the rest of the
	// egress-restart family since it's applied the same way.
	KindIronProxyDown: BucketEgressRestart,
	// Volumes hydrate via mutagen sync against an already-provisioned
	// guest directory — no VM cycle needed. Repo URL/Secret overrides
	// this default; see Change.Bucket().
	KindVolumeChange: BucketLive,
	KindRepoChange:   BucketLive,
	// Commands are declarative dispatch metadata (the run <name>
	// manifest), not a boot-time script — a live bundle rebuild
	// carries the change, no VM cycle needed.
	KindCommandsChange: BucketLive,
	// Guest gates take effect once the snapshot records them.
	KindGuestGateChange: BucketLive,
	// Bundle drift converges through the same live bundle-pipe path
	// as any other daemon-owned-blob change.
	KindBundleRefresh: BucketLive,
	// The bundle pipe ships the scripts to a running guest.
	KindScriptAdd:    BucketLive,
	KindScriptRemove: BucketLive,
	KindScriptChange: BucketLive,
	// Setting a checkout's origin runs in the running guest.
	KindOriginChange: BucketLive,
}

// Bucket returns the bucket this ChangeKind belongs to.
func (k ChangeKind) Bucket() Bucket { return changeBucket[k] }

// Change is one diff entry between old and new configs.
type Change struct {
	Kind    ChangeKind
	Service string // service name when applicable; empty otherwise
	Key     string // sub-key: env var name, sandbox port, domain
	Old     string // formatted previous value; empty for adds
	New     string // formatted new value; empty for removes
	Detail  string // freeform extra info for the formatter

	// Op, Field, OldValue, and NewValue are populated on KindRepoChange
	// and KindVolumeChange entries: Op categorizes the entry as an
	// add/remove of a whole map key or a mutation of one field on a key
	// present in both old and new; Field names that field (e.g. "URL",
	// "path"); OldValue/NewValue carry the typed field value (not the
	// formatted Old/New strings) for consumers that need the raw data
	// (e.g. apply-live's mutagen/repo-clone handling).
	Op                 Op
	Field              string
	OldValue, NewValue any

	// RepoBefore/RepoAfter and VolumeBefore/VolumeAfter carry the whole
	// repos.<name>/volumes.<name> entry (not just the one field named by
	// Field) on OpMutate KindRepoChange/KindVolumeChange entries.
	// apply-live's session management needs the full entry — Path,
	// Label, Ignore, URL, Secret — to resolve a session's name and
	// mirror path regardless of which single field triggered the diff
	// (e.g. an Ignore-only mutation still needs Label/Path to name the
	// session it recreates). RepoBefore is also set on KindOriginChange,
	// naming the checkout whose origin changes. nil for every other
	// ChangeKind and for OpAdd/OpRemove, which already carry the whole
	// entry via OldValue/NewValue.
	RepoBefore, RepoAfter     *schema.RepoConfig
	VolumeBefore, VolumeAfter *schema.Volume

	// Repo names the owning repo on a KindCommandsChange entry (paired
	// with Key, the command name); empty for every other ChangeKind.
	Repo string

	// PrimaryRepo marks a KindRepoChange to the repo that is primary
	// (schema.PrimaryRepoName) in the old or the new config.
	PrimaryRepo bool
}

// Bucket returns the bucket this Change belongs to. Most kinds route
// solely on Kind (see changeBucket); KindRepoChange is the one
// exception — a URL or Secret mutation requires an iron-proxy /
// VM-boot re-clone (BucketRestartVM) while every other repo field only
// affects the live mutagen session (BucketLive, changeBucket's
// default for KindRepoChange).
func (c Change) Bucket() Bucket {
	if c.Kind == KindRepoChange && (c.Field == "URL" || c.Field == "Secret") {
		return BucketRestartVM
	}
	if c.Kind == KindRepoChange && c.touchesPrimaryWorkspace() {
		return BucketRestartVM
	}
	return c.Kind.Bucket()
}

// touchesPrimaryWorkspace reports whether c adds, removes or changes
// the primary repo (any field), or toggles `primary:` on any repo. The
// primary is the guest workspace ($WORKSPACE); a live apply refuses a
// URL-less repo and does not move the workspace, so a restart
// provisions the change.
func (c Change) touchesPrimaryWorkspace() bool {
	return c.PrimaryRepo || c.Field == "Primary"
}

// FlavorKind names the recreate flavor required to apply a set of changes.
type FlavorKind int

const (
	FlavorLiveOnly FlavorKind = iota // no recreate, only live applies
	// FlavorRestartVM — requires VM stop + cold start, no teardown.
	// Reached whenever a change sits in BucketRestartVM (e.g.
	// KindMemoryChange) and nothing more severe is also pending.
	FlavorRestartVM
	FlavorTeardownVM // requires VM delete + cold start
)

// String implements fmt.Stringer so FlavorKind renders directly in %s
// format verbs (used by orchestrator's format.go and error messages).
func (f FlavorKind) String() string {
	switch f {
	case FlavorLiveOnly:
		return "live"
	case FlavorRestartVM:
		return "restart"
	case FlavorTeardownVM:
		return "teardown"
	}
	return "unknown"
}

// RecreateFlavor picks the max severity across all changes' buckets.
func RecreateFlavor(changes []Change) FlavorKind {
	max := FlavorLiveOnly
	for _, c := range changes {
		switch c.Bucket() {
		case BucketRestartVM:
			if max < FlavorRestartVM {
				max = FlavorRestartVM
			}
		case BucketTeardownVM:
			return FlavorTeardownVM // can't go higher
		}
	}
	return max
}

// ComputePortChanges returns diffs for service canonical ports between
// old and new configs, sorted by service name for determinism.
func ComputePortChanges(old, new schema.Config) []Change {
	names := unionServiceNames(old.Services, new.Services)
	var changes []Change
	for _, name := range names {
		oldPort := old.Services.Entries[name].Port
		newPort := new.Services.Entries[name].Port
		if oldPort == newPort {
			continue
		}
		switch {
		case oldPort == 0 && newPort != 0:
			changes = append(changes, Change{
				Kind: KindPortAdd, Service: name,
				Key: strconv.Itoa(newPort), New: strconv.Itoa(newPort),
			})
		case oldPort != 0 && newPort == 0:
			changes = append(changes, Change{
				Kind: KindPortRemove, Service: name,
				Key: strconv.Itoa(oldPort), Old: strconv.Itoa(oldPort),
			})
		default:
			changes = append(changes, Change{
				Kind: KindPortChange, Service: name,
				Key: strconv.Itoa(newPort),
				Old: strconv.Itoa(oldPort), New: strconv.Itoa(newPort),
			})
		}
	}
	return changes
}

// ComputeAllChanges returns the full set of diffs between old and new
// configs, in the order of the calls below.
// Within each section, service/volume/repo/command names are sorted
// alphabetically for determinism.
//
// `repoRoot` and `daemonRuntimeDir` are required by the templates diff
// to render the desired installer scripts (source reads and the
// rendering namespace, respectively). `lastAppliedTemplates` is the
// last-applied baseline (basename -> rendered content, from the
// daemon's persisted StateSnapshot); pass nil when there is none (e.g.
// cold-start with no prior snapshot), which surfaces every declared
// template as an add.
// `oldSecretHashes` is the last-applied SecretHashes map from the same
// snapshot; `newSecretHashes` is the freshly-hashed set the CLI just
// resolved. Both nil means "no secret drift to consider".
//
// `storedBundleFingerprint` is the last-applied
// StateSnapshot.BundleFingerprint (empty when the snapshot predates
// the field, or when no snapshot exists); `currentBundleFingerprint`
// is what the daemon would stamp on a fresh pipe right now. A caller
// that observes without converging (e.g. `devm status`) passes empty
// `currentBundleFingerprint` to silence the drift check; any other
// caller passes the value from `host.CurrentBundleFingerprint`.
// Drift emits a single `KindBundleRefresh` change routed through the
// existing bundle-pipe path.
func ComputeAllChanges(
	old, new schema.Config,
	repoRoot, daemonRuntimeDir string,
	lastAppliedTemplates map[string]string,
	oldSecretHashes, newSecretHashes map[string]string,
	storedBundleFingerprint, currentBundleFingerprint string,
) ([]Change, error) {
	var out []Change
	out = append(out, ComputePortChanges(old, new)...)
	out = append(out, computeNetworkChanges(old, new)...)
	out = append(out, computeGlobalEnvChanges(old, new)...)
	out = append(out, computeEnvChanges(old, new)...)
	out = append(out, computeServiceUnitChanges(old, new)...)
	out = append(out, computeDirectChanges(old, new)...)
	out = append(out, computeHostnameChanges(old, new)...)
	out = append(out, computePackagesChange(old, new)...)
	out = append(out, computeVolumeChanges(old, new)...)
	out = append(out, computeRepoChanges(old, new)...)
	out = append(out, computeCommandsChanges(old, new)...)
	out = append(out, computeImageChange(old, new)...)
	out = append(out, computeIdentityChange(old, new)...)
	out = append(out, computeDockerChanges(old, new)...)
	out = append(out, computeDiskChange(old, new)...)
	out = append(out, computeResourceChange(old, new)...)
	out = append(out, computeSwapChange(old, new)...)
	out = append(out, computeSnapshotChanges(old, new)...)
	out = append(out, computeCronChanges(old, new)...)
	out = append(out, computePathChange(old, new)...)
	out = append(out, computeGuestGateChanges(old, new)...)
	out = append(out, computeScriptChanges(old, new)...)
	out = append(out, computeOriginChanges(old, new)...)
	tmplChanges, err := ComputeTemplateChanges(new, repoRoot, daemonRuntimeDir, lastAppliedTemplates)
	if err != nil {
		return nil, err
	}
	out = append(out, tmplChanges...)
	out = append(out, computeSecretChanges(newSecretHashes, oldSecretHashes)...)
	// A baseline recorded before it held its config files (devm.yaml is
	// in every recorded set) gets them from the bundle pipe, whose
	// merge records the approved files.
	filesMissing := len(old.Files.DevmYAML) == 0 && len(new.Files.DevmYAML) > 0
	if filesMissing || (currentBundleFingerprint != "" && storedBundleFingerprint != currentBundleFingerprint) {
		out = append(out, Change{Kind: KindBundleRefresh})
	}
	return out, nil
}

// computeGuestGateChanges compares each guest: gate by its effective
// value, so an unset gate and an explicit true (the default) are equal.
func computeGuestGateChanges(old, new schema.Config) []Change {
	var out []Change
	for _, g := range []struct {
		key      string
		old, new bool
	}{
		{"propose", old.GuestProposeAllowed(), new.GuestProposeAllowed()},
		{"passthrough", old.GuestPassthroughAllowed(), new.GuestPassthroughAllowed()},
	} {
		if g.old != g.new {
			out = append(out, Change{
				Kind: KindGuestGateChange, Key: g.key,
				Old: strconv.FormatBool(g.old), New: strconv.FormatBool(g.new),
			})
		}
	}
	return out
}

// computeScriptChanges compares the bytes of devm.sh and devm.me.sh. An
// empty file counts as absent: the bundle ships neither.
func computeScriptChanges(old, new schema.Config) []Change {
	var out []Change
	for _, f := range []struct {
		name     string
		old, new []byte
	}{
		{"devm.sh", old.Files.DevmSH, new.Files.DevmSH},
		{"devm.me.sh", old.Files.DevmMeSH, new.Files.DevmMeSH},
	} {
		switch {
		case len(f.old) == 0 && len(f.new) > 0:
			out = append(out, Change{Kind: KindScriptAdd, Key: f.name})
		case len(f.old) > 0 && len(f.new) == 0:
			out = append(out, Change{Kind: KindScriptRemove, Key: f.name})
		case !bytes.Equal(f.old, f.new):
			out = append(out, Change{Kind: KindScriptChange, Key: f.name})
		}
	}
	return out
}

// computeOriginChanges compares the approved git origin a `repos:`
// entry with no `url:` takes. Only an entry old applied has a checkout
// whose origin, and credential host, can change in place; a new origin
// of none comes with no url-less entry in new (approve records one
// whenever new has such an entry), and that repo change is a restart,
// which applies the origin with it.
func computeOriginChanges(old, new schema.Config) []Change {
	if new.Files.Origin == nil || stringPtrEqual(old.Files.Origin, new.Files.Origin) {
		return nil
	}
	names := make([]string, 0, len(old.Repos))
	for name, r := range old.Repos {
		if r.URL == nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var out []Change
	for _, name := range names {
		before := old.Repos[name]
		out = append(out, Change{
			Kind: KindOriginChange, Key: name,
			Old: derefOrEmpty(old.Files.Origin), New: *new.Files.Origin,
			RepoBefore: &before,
		})
	}
	return out
}

func computePathChange(old, new schema.Config) []Change {
	if pathEqual(old.Path, new.Path) {
		return nil
	}
	return []Change{{
		Kind: KindPathChange,
		Old:  strings.Join(old.Path, ":"),
		New:  strings.Join(new.Path, ":"),
	}}
}

func pathEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// computeGlobalEnvChanges diffs the project-level env map (cfg.Env),
// distinct from computeEnvChanges below which diffs each service's own
// env block. Service is left empty on these Change entries to mark
// them as global-scoped — ApplyLive pipes cfg.Env unprefixed into
// /etc/environment via the devmbundle, so a global-scope change is real
// and must surface for reconcile to pick up.
func computeGlobalEnvChanges(old, new schema.Config) []Change {
	oEnv := globalEnvOf(old)
	nEnv := globalEnvOf(new)
	var out []Change
	for _, k := range unionStringKeys(oEnv, nEnv) {
		oVal, oOk := oEnv[k]
		nVal, nOk := nEnv[k]
		switch {
		case !oOk && nOk:
			out = append(out, Change{Kind: KindEnvAdd, Key: k, New: nVal})
		case oOk && !nOk:
			out = append(out, Change{Kind: KindEnvRemove, Key: k, Old: oVal})
		case oOk && nOk && oVal != nVal:
			out = append(out, Change{Kind: KindEnvChange, Key: k, Old: oVal, New: nVal})
		}
	}
	return out
}

func globalEnvOf(cfg schema.Config) map[string]string {
	out := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		out[k] = v.Render()
	}
	return out
}

func computeEnvChanges(old, new schema.Config) []Change {
	var out []Change
	for _, svc := range unionServiceNames(old.Services, new.Services) {
		oEnv := envOf(old.Services.Entries[svc])
		nEnv := envOf(new.Services.Entries[svc])
		for _, k := range unionStringKeys(oEnv, nEnv) {
			oVal, oOk := oEnv[k]
			nVal, nOk := nEnv[k]
			switch {
			case !oOk && nOk:
				out = append(out, Change{Kind: KindEnvAdd, Service: svc, Key: k, New: nVal})
			case oOk && !nOk:
				out = append(out, Change{Kind: KindEnvRemove, Service: svc, Key: k, Old: oVal})
			case oOk && nOk && oVal != nVal:
				out = append(out, Change{Kind: KindEnvChange, Service: svc, Key: k, Old: oVal, New: nVal})
			}
		}
	}
	return out
}

// computeServiceUnitChanges emits per-field changes for the Tart-era
// service unit fields (exec, restart, after, workdir, user, systemd).
// Each field maps to its own ChangeKind so the bucket logic and formatter
// can handle them individually.
func computeServiceUnitChanges(old, new schema.Config) []Change {
	var out []Change
	for _, svc := range unionServiceNames(old.Services, new.Services) {
		o, n := old.Services.Entries[svc], new.Services.Entries[svc]
		if o.ExecFunc != n.ExecFunc || !stringSliceEqual(o.ExecArgv, n.ExecArgv) {
			out = append(out, Change{Kind: KindServiceExecChange, Service: svc})
		}
		if o.Restart != n.Restart {
			out = append(out, Change{Kind: KindServiceRestartChange, Service: svc})
		}
		if !stringSliceEqual(o.After, n.After) {
			out = append(out, Change{Kind: KindServiceAfterChange, Service: svc})
		}
		if o.WorkDir != n.WorkDir {
			out = append(out, Change{Kind: KindServiceWorkdirChange, Service: svc})
		}
		if o.User != n.User {
			out = append(out, Change{Kind: KindServiceUserChange, Service: svc})
		}
		if o.Systemd != n.Systemd {
			out = append(out, Change{Kind: KindServiceSystemdOverrideChange, Service: svc})
		}
	}
	return out
}

// computeDirectChanges emits KindServiceDirectChange for services whose
// Direct field differs between old and new (covers add: absent→direct,
// remove: direct→absent, and flip).
func computeDirectChanges(old, new schema.Config) []Change {
	var out []Change
	for _, svc := range unionServiceNames(old.Services, new.Services) {
		o, n := old.Services.Entries[svc].Direct, new.Services.Entries[svc].Direct
		if o != n {
			out = append(out, Change{Kind: KindServiceDirectChange, Service: svc,
				Old: strconv.FormatBool(o), New: strconv.FormatBool(n)})
		}
	}
	return out
}

// computeHostnameChanges emits KindServiceHostnameChange for services whose
// hostname field differs between old and new.
func computeHostnameChanges(old, new schema.Config) []Change {
	var out []Change
	for _, svc := range unionServiceNames(old.Services, new.Services) {
		o, n := old.Services.Entries[svc], new.Services.Entries[svc]
		if o.Hostname != n.Hostname {
			out = append(out, Change{Kind: KindServiceHostnameChange, Service: svc,
				Old: o.Hostname, New: n.Hostname})
		}
	}
	return out
}

// PackageDrift diffs the `packages:` list between old and new config as a
// set — apt packages are unordered, so reordering the list is a no-op.
// Returns the package names present only in new (adds) and only in old
// (removes), both sorted for determinism. Shared by computePackagesChange
// (reconcile's live-VM diff) and the cold-start provisioner, which converges
// the same drift in a stopped VM's next boot open window instead.
func PackageDrift(old, new schema.Config) (adds, removes []string) {
	oldSet := make(map[string]struct{}, len(old.Packages))
	for _, p := range old.Packages {
		oldSet[p] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(new.Packages))
	for _, p := range new.Packages {
		newSet[p] = struct{}{}
	}
	for p := range newSet {
		if _, ok := oldSet[p]; !ok {
			adds = append(adds, p)
		}
	}
	for p := range oldSet {
		if _, ok := newSet[p]; !ok {
			removes = append(removes, p)
		}
	}
	sort.Strings(adds)
	sort.Strings(removes)
	return adds, removes
}

// computePackagesChange diffs the `packages:` list as a set — apt
// packages are unordered, so reordering the list is a no-op. Emits one
// KindPackageAdd/KindPackageRemove per package present in exactly one
// of old/new, adds sorted before removes.
func computePackagesChange(old, new schema.Config) []Change {
	adds, removes := PackageDrift(old, new)
	var out []Change
	for _, p := range adds {
		out = append(out, Change{Kind: KindPackageAdd, Key: p, New: p})
	}
	for _, p := range removes {
		out = append(out, Change{Kind: KindPackageRemove, Key: p, Old: p})
	}
	return out
}

// computeVolumeChanges emits one KindVolumeChange per changed
// Config.Volumes entry. A key present in exactly one of old/new emits
// a single OpAdd/OpRemove Change; a key present in both emits one
// OpMutate Change per changed field (path, label, ignore). Sorted by
// name for deterministic output.
func computeVolumeChanges(old, new schema.Config) []Change {
	var out []Change
	for _, n := range unionVolumeNames(old.Volumes, new.Volumes) {
		oldVol, oldOk := old.Volumes[n]
		newVol, newOk := new.Volumes[n]
		switch {
		case !oldOk && newOk:
			out = append(out, Change{Kind: KindVolumeChange, Op: OpAdd, Key: n,
				New: newVol.Path, NewValue: newVol})
		case oldOk && !newOk:
			out = append(out, Change{Kind: KindVolumeChange, Op: OpRemove, Key: n,
				Old: oldVol.Path, OldValue: oldVol})
		default:
			out = append(out, volumeFieldChanges(n, oldVol, newVol)...)
		}
	}
	return out
}

// volumeFieldChanges diffs a single volume present in both old and new,
// emitting one OpMutate Change per field that differs.
func volumeFieldChanges(name string, o, n schema.Volume) []Change {
	var out []Change
	if o.Path != n.Path {
		out = append(out, Change{Kind: KindVolumeChange, Op: OpMutate, Key: name, Field: "path",
			Old: o.Path, New: n.Path, OldValue: o.Path, NewValue: n.Path,
			VolumeBefore: &o, VolumeAfter: &n})
	}
	if !stringPtrEqual(o.Label, n.Label) {
		out = append(out, Change{Kind: KindVolumeChange, Op: OpMutate, Key: name, Field: "label",
			Old: formatStringPtr(o.Label), New: formatStringPtr(n.Label),
			OldValue: o.Label, NewValue: n.Label,
			VolumeBefore: &o, VolumeAfter: &n})
	}
	if !stringSliceEqual(o.Ignore, n.Ignore) {
		out = append(out, Change{Kind: KindVolumeChange, Op: OpMutate, Key: name, Field: "ignore",
			Old: strings.Join(o.Ignore, ","), New: strings.Join(n.Ignore, ","),
			OldValue: o.Ignore, NewValue: n.Ignore,
			VolumeBefore: &o, VolumeAfter: &n})
	}
	return out
}

// computeRepoChanges emits one KindRepoChange per changed
// Config.Repos entry. A key present in exactly one of old/new emits a
// single OpAdd/OpRemove Change; a key present in both emits one
// OpMutate Change per changed field (URL, Secret, Label, Volume,
// Primary, Ignore). Sorted by name for deterministic output.
func computeRepoChanges(old, new schema.Config) []Change {
	var out []Change
	oldPrimary, newPrimary := schema.PrimaryRepoName(old.Repos), schema.PrimaryRepoName(new.Repos)
	for _, n := range unionRepoNames(old.Repos, new.Repos) {
		oldRepo, oldOk := old.Repos[n]
		newRepo, newOk := new.Repos[n]
		var changes []Change
		switch {
		case !oldOk && newOk:
			changes = []Change{{Kind: KindRepoChange, Op: OpAdd, Key: n, NewValue: newRepo}}
		case oldOk && !newOk:
			changes = []Change{{Kind: KindRepoChange, Op: OpRemove, Key: n, OldValue: oldRepo}}
		default:
			changes = repoFieldChanges(n, oldRepo, newRepo)
		}
		for i := range changes {
			changes[i].PrimaryRepo = n == oldPrimary || n == newPrimary
		}
		out = append(out, changes...)
	}
	return out
}

// repoFieldChanges diffs a single repo present in both old and new,
// emitting one OpMutate Change per field that differs. Field names
// match the RepoConfig Go field names (not the yaml tags) so
// Change.Bucket()'s URL/Secret check and any downstream apply-live
// switch can compare against them directly.
func repoFieldChanges(name string, o, n schema.RepoConfig) []Change {
	var out []Change
	if !stringPtrEqual(o.URL, n.URL) {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "URL",
			Old: formatStringPtr(o.URL), New: formatStringPtr(n.URL),
			OldValue: o.URL, NewValue: n.URL,
			RepoBefore: &o, RepoAfter: &n})
	}
	if o.Secret != n.Secret {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "Secret",
			Old: o.Secret, New: n.Secret, OldValue: o.Secret, NewValue: n.Secret,
			RepoBefore: &o, RepoAfter: &n})
	}
	if !stringPtrEqual(o.Label, n.Label) {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "Label",
			Old: formatStringPtr(o.Label), New: formatStringPtr(n.Label),
			OldValue: o.Label, NewValue: n.Label,
			RepoBefore: &o, RepoAfter: &n})
	}
	if !boolPtrEqual(o.Volume, n.Volume) {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "Volume",
			Old: formatBoolPtr(o.Volume), New: formatBoolPtr(n.Volume),
			OldValue: o.Volume, NewValue: n.Volume,
			RepoBefore: &o, RepoAfter: &n})
	}
	if !boolPtrEqual(o.Primary, n.Primary) {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "Primary",
			Old: formatBoolPtr(o.Primary), New: formatBoolPtr(n.Primary),
			OldValue: o.Primary, NewValue: n.Primary,
			RepoBefore: &o, RepoAfter: &n})
	}
	if !stringSliceEqual(o.Ignore, n.Ignore) {
		out = append(out, Change{Kind: KindRepoChange, Op: OpMutate, Key: name, Field: "Ignore",
			Old: strings.Join(o.Ignore, ","), New: strings.Join(n.Ignore, ","),
			OldValue: o.Ignore, NewValue: n.Ignore,
			RepoBefore: &o, RepoAfter: &n})
	}
	return out
}

// computeCommandsChanges emits one KindCommandsChange per changed
// function name across every repo's `commands:` list. A name present
// in exactly one of old/new emits a single OpAdd/OpRemove Change.
// Repos are walked in sorted order (unionRepoNames) and each repo's
// commands in sorted order (unionCommandNames), so output is fully
// deterministic regardless of map iteration order.
func computeCommandsChanges(old, new schema.Config) []Change {
	var out []Change
	for _, repoName := range unionRepoNames(old.Repos, new.Repos) {
		oldCmds := old.Repos[repoName].Commands
		newCmds := new.Repos[repoName].Commands
		oldSet := stringSet(oldCmds)
		newSet := stringSet(newCmds)
		for _, cmdName := range unionCommandNames(oldCmds, newCmds) {
			_, oldOk := oldSet[cmdName]
			_, newOk := newSet[cmdName]
			switch {
			case !oldOk && newOk:
				out = append(out, Change{Kind: KindCommandsChange, Op: OpAdd, Repo: repoName, Key: cmdName,
					New: cmdName, NewValue: cmdName})
			case oldOk && !newOk:
				out = append(out, Change{Kind: KindCommandsChange, Op: OpRemove, Repo: repoName, Key: cmdName,
					Old: cmdName, OldValue: cmdName})
			}
		}
	}
	return out
}

// stringSet builds a lookup set from a string slice.
func stringSet(s []string) map[string]struct{} {
	set := make(map[string]struct{}, len(s))
	for _, v := range s {
		set[v] = struct{}{}
	}
	return set
}

// unionCommandNames returns the sorted union of names across both
// per-repo Commands lists, for deterministic diff-walk ordering.
func unionCommandNames(a, b []string) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for _, k := range a {
		set[k] = struct{}{}
	}
	for _, k := range b {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// unionVolumeNames returns the sorted union of keys across both
// Volumes maps, for deterministic diff-walk ordering.
func unionVolumeNames(a, b map[string]schema.Volume) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// unionRepoNames returns the sorted union of keys across both Repos
// maps, for deterministic diff-walk ordering.
func unionRepoNames(a, b map[string]schema.RepoConfig) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// stringPtrEqual compares two string pointers: both nil is equal, one
// nil and one non-nil is not equal, and both non-nil compares the
// dereferenced values.
func stringPtrEqual(a, b *string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// boolPtrEqual compares two bool pointers: both nil is equal, one nil
// and one non-nil is not equal, and both non-nil compares the
// dereferenced values.
func boolPtrEqual(a, b *bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// formatStringPtr renders a *string for a Change's Old/New display:
// empty string when nil, the dereferenced value otherwise.
func formatStringPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// formatBoolPtr renders a *bool for a Change's Old/New display: empty
// string when nil, "true"/"false" otherwise.
func formatBoolPtr(p *bool) string {
	if p == nil {
		return ""
	}
	return strconv.FormatBool(*p)
}

func computeImageChange(old, new schema.Config) []Change {
	if old.BaseImage == new.BaseImage {
		return nil
	}
	return []Change{{Kind: KindImageChange}}
}

func computeIdentityChange(old, new schema.Config) []Change {
	if old.Project == new.Project {
		return nil
	}
	return []Change{{Kind: KindIdentityChange}}
}

// computeDockerChanges emits one Change per differing facet of the
// docker block: the on/off toggle (KindDockerEnabledChange — covering
// both an Enabled flip and a whole-block nil↔non-nil transition that
// changes the effective enabled state) and buildCache sizing
// (KindDockerBuildCacheChange — pointer contents differ). Both may
// fire together when a user turns docker on and sets buildCache in
// the same edit.
func computeDockerChanges(old, new schema.Config) []Change {
	var out []Change
	if old.DockerEnabled() != new.DockerEnabled() {
		out = append(out, Change{Kind: KindDockerEnabledChange})
	}
	if !stringPtrEqual(dockerBuildCache(old), dockerBuildCache(new)) {
		out = append(out, Change{
			Kind: KindDockerBuildCacheChange,
			Old:  formatStringPtr(dockerBuildCache(old)),
			New:  formatStringPtr(dockerBuildCache(new)),
		})
	}
	return out
}

// dockerBuildCache returns the BuildCache pointer from cfg.Docker, or
// nil when the whole block is absent — so a nil-block config compares
// equal to a non-nil block with no buildCache set.
func dockerBuildCache(c schema.Config) *string {
	if c.Docker == nil {
		return nil
	}
	return c.Docker.BuildCache
}

// computeSwapChange emits KindSwapChange when cfg.Swap's pointer
// contents differ (nil↔non-nil or two different strings).
func computeSwapChange(old, new schema.Config) []Change {
	if stringPtrEqual(old.Swap, new.Swap) {
		return nil
	}
	return []Change{{
		Kind: KindSwapChange,
		Old:  formatStringPtr(old.Swap),
		New:  formatStringPtr(new.Swap),
	}}
}

// computeSnapshotChanges emits one Change per differing snapshots
// entry. A name present in exactly one of old/new emits
// KindSnapshotEntryAdd / KindSnapshotEntryRemove (Key = entry name);
// a name present in both with any of its fields different emits a
// single KindSnapshotEntryChange — the restart bucket applies to the
// entry as a whole, so a per-field fan-out would be noise. The walk
// iterates new.Snapshots in declared order for add/change detection,
// then old.Snapshots for removes, so output ordering is deterministic.
func computeSnapshotChanges(old, new schema.Config) []Change {
	var out []Change
	for name, newSnap := range new.Snapshots.Iter() {
		oldSnap, ok := old.Snapshots.Get(name)
		if !ok {
			out = append(out, Change{Kind: KindSnapshotEntryAdd, Key: name})
			continue
		}
		if !snapshotEqual(oldSnap, newSnap) {
			out = append(out, Change{Kind: KindSnapshotEntryChange, Key: name})
		}
	}
	for name := range old.Snapshots.Iter() {
		if _, ok := new.Snapshots.Get(name); !ok {
			out = append(out, Change{Kind: KindSnapshotEntryRemove, Key: name})
		}
	}
	return out
}

// computeCronChanges emits one Change per differing cron entry, keyed
// by function name, in sorted order so output is deterministic.
func computeCronChanges(old, new schema.Config) []Change {
	var out []Change
	for _, fn := range slices.Sorted(maps.Keys(new.Cron)) {
		oldSpec, ok := old.Cron[fn]
		switch {
		case !ok:
			out = append(out, Change{Kind: KindCronAdd, Key: fn, New: new.Cron[fn]})
		case oldSpec != new.Cron[fn]:
			out = append(out, Change{Kind: KindCronChange, Key: fn, Old: oldSpec, New: new.Cron[fn]})
		}
	}
	for _, fn := range slices.Sorted(maps.Keys(old.Cron)) {
		if _, ok := new.Cron[fn]; !ok {
			out = append(out, Change{Kind: KindCronRemove, Key: fn, Old: old.Cron[fn]})
		}
	}
	return out
}

// snapshotEqual reports whether two Snapshot values hold the same
// field values — both nil at a slot or both non-nil with equal
// dereferenced values counts as equal. Timeout compares each nested
// sub-field (pre / step / post) so a change in any phase surfaces as
// a change.
func snapshotEqual(a, b schema.Snapshot) bool {
	return stringPtrEqual(a.Path, b.Path) &&
		stringPtrEqual(a.Cron, b.Cron) &&
		intPtrEqual(a.Keep, b.Keep) &&
		boolPtrEqual(a.OnStop, b.OnStop) &&
		boolPtrEqual(a.OnTeardown, b.OnTeardown) &&
		snapshotTimeoutEqual(a.Timeout, b.Timeout)
}

// snapshotTimeoutEqual reports whether two *SnapshotTimeout values
// hold the same per-phase values. Both nil ⇒ equal; one nil and one
// non-nil ⇒ not equal; both non-nil compares each sub-field pointer.
func snapshotTimeoutEqual(a, b *schema.SnapshotTimeout) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return stringPtrEqual(a.Pre, b.Pre) &&
		stringPtrEqual(a.Step, b.Step) &&
		stringPtrEqual(a.Post, b.Post)
}

// intPtrEqual compares two int pointers: both nil is equal, one nil
// and one non-nil is not equal, and both non-nil compares the
// dereferenced values.
func intPtrEqual(a, b *int) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// effectiveDiskGB is the VM disk size a config targets: the explicit
// `disk:` override when set, else the base image default. Comparing
// effective sizes means adding `disk: 32G` (equal to the default) is
// not treated as a change.
//
// schema.ParseDiskSize's error is intentionally ignored — Config.Validate
// at load time rejects malformed strings before this ever runs.
func effectiveDiskGB(c schema.Config) int {
	if c.Disk != nil {
		n, _ := schema.ParseDiskSize(*c.Disk)
		return n
	}
	return schema.DefaultDiskSizeGB
}

func computeDiskChange(old, new schema.Config) []Change {
	o, n := effectiveDiskGB(old), effectiveDiskGB(new)
	if o == n {
		return nil
	}
	return []Change{{
		Kind: KindDiskChange,
		Old:  fmt.Sprintf("%dG", o),
		New:  fmt.Sprintf("%dG", n),
	}}
}

// computeResourceChange diffs Memory and Cpu independently, emitting
// one Change per field that transitioned (nil→non-nil, non-nil→nil,
// or non-nil→different-non-nil).
//
// Display formatting: nil is rendered as "(default)" so a
// nil→non-nil transition reads "(default) → 8G".
func computeResourceChange(old, new schema.Config) []Change {
	var out []Change

	if !stringPtrEqual(old.Memory, new.Memory) {
		out = append(out, Change{
			Kind: KindMemoryChange,
			Old:  formatMemory(old.Memory),
			New:  formatMemory(new.Memory),
		})
	}

	if !intPtrEqual(old.Cpu, new.Cpu) {
		out = append(out, Change{
			Kind: KindCpuChange,
			Old:  formatCpu(old.Cpu),
			New:  formatCpu(new.Cpu),
		})
	}

	return out
}

func formatMemory(p *string) string {
	if p == nil {
		return "(default)"
	}
	return *p
}

func formatCpu(p *int) string {
	if p == nil {
		return "(default)"
	}
	return fmt.Sprintf("%d", *p)
}

// computeNetworkChanges diffs cfg.Network.Domains() between old and
// new configs. Order-preserving on the input list would be
// unnecessary — a sorted comparison keeps diff output deterministic
// regardless of the yaml order in the user's file.
func computeNetworkChanges(old, new schema.Config) []Change {
	oldSet := make(map[string]struct{}, len(old.Network.Domains()))
	for _, h := range old.Network.Domains() {
		oldSet[h] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(new.Network.Domains()))
	for _, h := range new.Network.Domains() {
		newSet[h] = struct{}{}
	}
	var out []Change
	for _, h := range new.Network.Domains() {
		if _, ok := oldSet[h]; !ok {
			out = append(out, Change{Kind: KindNetworkAdd, Key: h, New: h})
		}
	}
	for _, h := range old.Network.Domains() {
		if _, ok := newSet[h]; !ok {
			out = append(out, Change{Kind: KindNetworkRemove, Key: h, Old: h})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

func envOf(s schema.Service) map[string]string {
	out := make(map[string]string, len(s.Env))
	for k, v := range s.Env {
		out[k] = v.Render()
	}
	return out
}

func unionStringKeys(a, b map[string]string) []string {
	set := make(map[string]struct{})
	for k := range a {
		set[k] = struct{}{}
	}
	for k := range b {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func unionServiceNames(a, b schema.OrderedMap[schema.Service]) []string {
	set := make(map[string]struct{})
	for k := range a.Entries {
		set[k] = struct{}{}
	}
	for k := range b.Entries {
		set[k] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// computeSecretChanges diffs a {name: hash} map of resolved secret
// values. Compared against the last-applied snapshot's SecretHashes,
// this catches keychain-value rotation that the reference-syntax
// env-diff misses.
//
// Adds and removes cover the ref-lifecycle too (a new `!secret NAME`
// entry means newHashes has NAME that oldHashes doesn't), so
// KindSecret* is the canonical bucket-carrier for iron-proxy-restart;
// KindEnv* still fires for the env reference itself but is bucketed
// as BucketLive.
func computeSecretChanges(newHashes, oldHashes map[string]string) []Change {
	names := make(map[string]struct{}, len(newHashes)+len(oldHashes))
	for n := range newHashes {
		names[n] = struct{}{}
	}
	for n := range oldHashes {
		names[n] = struct{}{}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	var out []Change
	for _, n := range sorted {
		nv, nOk := newHashes[n]
		ov, oOk := oldHashes[n]
		switch {
		case nOk && !oOk:
			out = append(out, Change{Kind: KindSecretAdd, Key: n})
		case !nOk && oOk:
			out = append(out, Change{Kind: KindSecretRemove, Key: n})
		case nOk && oOk && nv != ov:
			out = append(out, Change{Kind: KindSecretChange, Key: n})
		}
	}
	return out
}

// ComputeTemplateChanges diffs the installer scripts that would be
// produced from `new` against `lastApplied`, the rendered content of
// each template as of the last successful apply (basename -> content),
// sourced from the daemon's persisted StateSnapshot.TemplateContents.
// Pass nil when there is no prior snapshot; every declared template
// then surfaces as an add.
//
// Emits a Change per template that would differ from its last-applied
// content (including newly-added templates) and a Change per
// last-applied template that is no longer in the new config (removal).
func ComputeTemplateChanges(new schema.Config, repoRoot, daemonRuntimeDir string, lastApplied map[string]string) ([]Change, error) {
	desired, err := render.RenderTemplates(new, repoRoot, daemonRuntimeDir, new.Project.Name)
	if err != nil {
		return nil, fmt.Errorf("compute templates: %w", err)
	}

	// Map basename -> service+output for the new set (so we can recover
	// detail when reporting). Walk the cfg again deterministically.
	type meta struct{ Service, Output string }
	desiredMeta := map[string]meta{}
	svcNames := make([]string, 0, new.Services.Len())
	for n := range new.Services.Entries {
		svcNames = append(svcNames, n)
	}
	sort.Strings(svcNames)
	idx := 0
	for _, svc := range svcNames {
		for _, tmpl := range new.Services.Entries[svc].Templates {
			base := fmt.Sprintf("%02d-%s-%s.sh", idx, svc, filepath.Base(tmpl.Output))
			desiredMeta[base] = meta{Service: svc, Output: tmpl.Output}
			idx++
		}
	}

	desiredBasenames := make(map[string]struct{}, len(desired))
	for path := range desired {
		desiredBasenames[filepath.Base(path)] = struct{}{}
	}

	var out []Change
	// Additions + changes.
	for path, content := range desired {
		base := filepath.Base(path)
		m := desiredMeta[base]
		existing, ok := lastApplied[base]
		if !ok {
			out = append(out, Change{
				Kind: KindTemplateChange, Service: m.Service, Detail: m.Output,
				New: "installed",
			})
			continue
		}
		if existing != content {
			out = append(out, Change{
				Kind: KindTemplateChange, Service: m.Service, Detail: m.Output,
				Old: "previous", New: "updated",
			})
		}
	}
	// Removals.
	for base := range lastApplied {
		if _, ok := desiredBasenames[base]; ok {
			continue
		}
		out = append(out, Change{
			Kind: KindTemplateChange, Service: "", Detail: base,
			Old: "previous",
		})
	}

	// Deterministic ordering by detail (output path / basename).
	sort.Slice(out, func(i, j int) bool { return out[i].Detail < out[j].Detail })
	return out, nil
}
