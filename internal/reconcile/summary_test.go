package reconcile

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSummary_Template(t *testing.T) {
	// Added template.
	added := Change{Kind: KindTemplateChange, Service: "web", Detail: "/etc/nginx/nginx.conf", New: "installed"}
	assert.Equal(t, "+ template: web → /etc/nginx/nginx.conf", added.Summary())

	// Changed template.
	changed := Change{Kind: KindTemplateChange, Service: "web", Detail: "/etc/nginx/nginx.conf", Old: "previous", New: "updated"}
	assert.Equal(t, "~ template: web → /etc/nginx/nginx.conf", changed.Summary())

	// Removed template.
	removed := Change{Kind: KindTemplateChange, Service: "", Detail: "00-web-nginx.conf.sh", Old: "previous"}
	assert.Equal(t, "- template: 00-web-nginx.conf.sh (sandbox file persists; recreate to wipe)", removed.Summary())

	// JSON mapping.
	assert.Equal(t, "template_change", KindTemplateChange.Name())
}

func TestSummary_ServiceDirect(t *testing.T) {
	turnedOn := Change{Kind: KindServiceDirectChange, Service: "db", Old: "false", New: "true"}
	assert.Equal(t, "~ service direct: db: on", turnedOn.Summary())

	turnedOff := Change{Kind: KindServiceDirectChange, Service: "db", Old: "true", New: "false"}
	assert.Equal(t, "~ service direct: db: off", turnedOff.Summary())

	assert.Equal(t, "service_direct_change", KindServiceDirectChange.Name())
}

func TestSummary_Package(t *testing.T) {
	added := Change{Kind: KindPackageAdd, Key: "ripgrep", New: "ripgrep"}
	assert.Equal(t, "+ package ripgrep", added.Summary())
	assert.Equal(t, "package_add", KindPackageAdd.Name())

	removed := Change{Kind: KindPackageRemove, Key: "jq", Old: "jq"}
	assert.Equal(t, "- package jq", removed.Summary())
	assert.Equal(t, "package_remove", KindPackageRemove.Name())
}

func TestSummary_KindMemoryChange(t *testing.T) {
	ch := Change{
		Kind: KindMemoryChange,
		Old:  "(default)",
		New:  "8G",
	}
	assert.Equal(t, "~ memory: (default) → 8G", ch.Summary())
}

func TestSummary_KindCpuChange(t *testing.T) {
	ch := Change{
		Kind: KindCpuChange,
		Old:  "6",
		New:  "(default)",
	}
	assert.Equal(t, "~ cpu: 6 → (default)", ch.Summary())
}

func TestSummary_KindRepoChange_Add(t *testing.T) {
	ch := Change{Kind: KindRepoChange, Op: OpAdd, Key: "main"}
	assert.Equal(t, "+ repo main", ch.Summary())
}

func TestSummary_KindRepoChange_Remove(t *testing.T) {
	ch := Change{Kind: KindRepoChange, Op: OpRemove, Key: "main"}
	assert.Equal(t, "- repo main", ch.Summary())
}

func TestSummary_KindRepoChange_URLMutate(t *testing.T) {
	oldURL, newURL := "git@example.com:a/b.git", "git@example.com:a/c.git"
	ch := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "main", Field: "URL",
		OldValue: &oldURL, NewValue: &newURL,
	}
	assert.Equal(t, `~ repo main.URL: "git@example.com:a/b.git" → "git@example.com:a/c.git"`, ch.Summary())
}

func TestSummary_KindRepoChange_URLMutate_TruncatesLongValue(t *testing.T) {
	oldURL := strings.Repeat("x", 100)
	newURL := "git@example.com:a/c.git"
	ch := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "main", Field: "URL",
		OldValue: &oldURL, NewValue: &newURL,
	}
	got := ch.Summary()
	assert.Contains(t, got, "…")
	assert.NotContains(t, got, strings.Repeat("x", 100))
}

func TestSummary_KindRepoChange_LabelMutate(t *testing.T) {
	newLabel := "main"
	ch := Change{
		Kind: KindRepoChange, Op: OpMutate, Key: "main", Field: "Label",
		OldValue: (*string)(nil), NewValue: &newLabel,
	}
	assert.Equal(t, `~ repo main.Label: (unset) → "main"`, ch.Summary())
}

func TestSummary_KindVolumeChange_Add(t *testing.T) {
	ch := Change{Kind: KindVolumeChange, Op: OpAdd, Key: "claude", New: "/home/devm/.claude"}
	assert.Equal(t, "+ volume claude at /home/devm/.claude", ch.Summary())
}

func TestSummary_KindVolumeChange_Remove(t *testing.T) {
	ch := Change{Kind: KindVolumeChange, Op: OpRemove, Key: "old-name"}
	assert.Equal(t, "- volume old-name", ch.Summary())
}

func TestSummary_KindVolumeChange_LabelMutate(t *testing.T) {
	oldLabel, newLabel := "old-label", "new-label"
	ch := Change{
		Kind: KindVolumeChange, Op: OpMutate, Key: "claude", Field: "label",
		OldValue: &oldLabel, NewValue: &newLabel,
	}
	assert.Equal(t, `~ volume claude.label: "old-label" → "new-label"`, ch.Summary())
}

func TestSummary_KindCommandsChange(t *testing.T) {
	added := Change{Kind: KindCommandsChange, Op: OpAdd, Repo: "main", Key: "install"}
	assert.Equal(t, "+ command main/install", added.Summary())

	removed := Change{Kind: KindCommandsChange, Op: OpRemove, Repo: "main", Key: "install"}
	assert.Equal(t, "- command main/install", removed.Summary())

	oldExec, newExec := "pnpm install", "pnpm install --frozen-lockfile"
	execMutate := Change{
		Kind: KindCommandsChange, Op: OpMutate, Repo: "main", Key: "install", Field: "Exec",
		OldValue: oldExec, NewValue: newExec,
	}
	assert.Equal(t, `~ command main/install.Exec: "pnpm install" → "pnpm install --frozen-lockfile"`, execMutate.Summary())

	newStartup := true
	startupMutate := Change{
		Kind: KindCommandsChange, Op: OpMutate, Repo: "main", Key: "install", Field: "Startup",
		OldValue: (*bool)(nil), NewValue: &newStartup,
	}
	assert.Equal(t, `~ command main/install.Startup: (unset) → "true"`, startupMutate.Summary())

	assert.Equal(t, "commands_change", KindCommandsChange.Name())
}

// TestKindName_HandlesBundleRefreshAndPathChange pins that
// ChangeKind.Name maps the newer kinds explicitly rather than falling
// through to "unknown" — otherwise `devm reconcile --json` would
// silently regress on any reconcile whose changes include one of these.
func TestKindName_HandlesBundleRefreshAndPathChange(t *testing.T) {
	assert.Equal(t, "bundle_refresh", KindBundleRefresh.Name())
	assert.Equal(t, "path_change", KindPathChange.Name())
}

// Every ChangeKind must have a JSON name and a human rendering; a kind
// added without one fails here.
func TestEveryChangeKindIsSummarized(t *testing.T) {
	for _, k := range AllKinds() {
		assert.NotEqual(t, "unknown", k.Name(), "Name missing kind %d", k)
		c := Change{Kind: k}
		if k.Bucket() == BucketEgressRestart {
			assert.NotEqual(t, "(unknown iron-proxy change)", c.EgressSummary(), "EgressSummary missing kind %d", k)
		}
		assert.NotEqual(t, "(unknown change)", c.Summary(), "Summary missing kind %d", k)
	}
}

func TestSummary_Cron(t *testing.T) {
	added := Change{Kind: KindCronAdd, Key: "backup", New: "0 3 * * *"}
	assert.Equal(t, `+ cron backup: "0 3 * * *"`, added.Summary())
	assert.Equal(t, "cron_add", KindCronAdd.Name())

	removed := Change{Kind: KindCronRemove, Key: "backup", Old: "0 3 * * *"}
	assert.Equal(t, "- cron backup", removed.Summary())
	assert.Equal(t, "cron_remove", KindCronRemove.Name())

	changed := Change{Kind: KindCronChange, Key: "backup", Old: "0 3 * * *", New: "0 4 * * *"}
	assert.Equal(t, `~ cron backup: "0 3 * * *" → "0 4 * * *"`, changed.Summary())
	assert.Equal(t, "cron_change", KindCronChange.Name())
}

func TestSummary_GuestGate(t *testing.T) {
	c := Change{Kind: KindGuestGateChange, Key: "passthrough", Old: "false", New: "true"}
	assert.Equal(t, "~ guest.passthrough: false → true", c.Summary())
	assert.Equal(t, "guest_gate_change", KindGuestGateChange.Name())
}

func TestSummary_SnapshotEntry(t *testing.T) {
	assert.Equal(t, "+ snapshot pg", Change{Kind: KindSnapshotEntryAdd, Key: "pg"}.Summary())
	assert.Equal(t, "- snapshot pg", Change{Kind: KindSnapshotEntryRemove, Key: "pg"}.Summary())
	assert.Equal(t, "~ snapshot pg", Change{Kind: KindSnapshotEntryChange, Key: "pg"}.Summary())
	assert.Equal(t, "snapshot_entry_add", KindSnapshotEntryAdd.Name())
	assert.Equal(t, "snapshot_entry_remove", KindSnapshotEntryRemove.Name())
	assert.Equal(t, "snapshot_entry_change", KindSnapshotEntryChange.Name())
}

func TestSummary_Script(t *testing.T) {
	assert.Equal(t, "+ script devm.me.sh", Change{Kind: KindScriptAdd, Key: "devm.me.sh"}.Summary())
	assert.Equal(t, "- script devm.me.sh", Change{Kind: KindScriptRemove, Key: "devm.me.sh"}.Summary())
	assert.Equal(t, "~ script devm.sh", Change{Kind: KindScriptChange, Key: "devm.sh"}.Summary())
	assert.Equal(t, "script_add", KindScriptAdd.Name())
	assert.Equal(t, "script_remove", KindScriptRemove.Name())
	assert.Equal(t, "script_change", KindScriptChange.Name())
}

func TestSummary_Origin(t *testing.T) {
	c := Change{Kind: KindOriginChange, Key: "main", Old: "https://github.com/a/p.git", New: "https://gitlab.example.com/a/p.git"}
	assert.Equal(t, `~ repos.main origin: "https://github.com/a/p.git" → "https://gitlab.example.com/a/p.git"`, c.Summary())
	assert.Equal(t, `~ repos.main credential: scoped to origin "https://gitlab.example.com/a/p.git"`, c.EgressSummary())
	none := Change{Kind: KindOriginChange, Key: "main", New: "https://github.com/a/p.git"}
	assert.Equal(t, `~ repos.main origin: (none) → "https://github.com/a/p.git"`, none.Summary())
	assert.Equal(t, "origin_change", KindOriginChange.Name())
}

func TestSummary_BundleRefreshAndPath(t *testing.T) {
	assert.Equal(t, "~ bundle: refreshed (daemon fingerprint updated)", Change{Kind: KindBundleRefresh}.Summary())
	assert.Equal(t, `~ path: "/old" → "/new"`, Change{Kind: KindPathChange, Old: "/old", New: "/new"}.Summary())
}

// An ignore list renders joined; a list that is not set renders as
// such.
func TestSummary_IgnoreList(t *testing.T) {
	set := Change{Kind: KindVolumeChange, Op: OpMutate, Key: "data", Field: "ignore", OldValue: []string(nil), NewValue: []string{"a", "b"}}
	assert.Equal(t, `~ volume data.ignore: (unset) → "a,b"`, set.Summary())
	unset := Change{Kind: KindRepoChange, Op: OpMutate, Key: "main", Field: "Ignore", OldValue: []string{"a"}, NewValue: []string(nil)}
	assert.Equal(t, `~ repo main.Ignore: "a" → (unset)`, unset.Summary())
}

// A secret change a stopped VM lists as pending has a line of its own.
func TestSummary_Secret(t *testing.T) {
	assert.Equal(t, "~ secret rotated: tok", Change{Kind: KindSecretChange, Key: "tok"}.Summary())
	assert.Equal(t, "+ secret: tok", Change{Kind: KindSecretAdd, Key: "tok"}.Summary())
}
