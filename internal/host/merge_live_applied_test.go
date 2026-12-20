package host

import (
	"testing"

	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeLiveApplied_Cron(t *testing.T) {
	cases := []struct {
		name    string
		old     map[string]string
		new     map[string]string
		applied reconcile.Change
	}{
		{
			name:    "add",
			old:     map[string]string{"a": "0 1 * * *"},
			new:     map[string]string{"a": "0 1 * * *", "b": "0 2 * * *"},
			applied: reconcile.Change{Kind: reconcile.KindCronAdd, Key: "b", New: "0 2 * * *"},
		},
		{
			name:    "remove",
			old:     map[string]string{"a": "0 1 * * *", "b": "0 2 * * *"},
			new:     map[string]string{"a": "0 1 * * *"},
			applied: reconcile.Change{Kind: reconcile.KindCronRemove, Key: "b", Old: "0 2 * * *"},
		},
		{
			name:    "change",
			old:     map[string]string{"a": "0 1 * * *"},
			new:     map[string]string{"a": "0 5 * * *"},
			applied: reconcile.Change{Kind: reconcile.KindCronChange, Key: "a", Old: "0 1 * * *", New: "0 5 * * *"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := schema.Config{Project: schema.Project{Name: "p"}, Cron: tc.old}
			newCfg := schema.Config{
				Project: schema.Project{Name: "p"},
				Cron:    tc.new,
				// Teardown-bucket change pending alongside; not applied live.
				Docker: &schema.DockerConfig{Enabled: true},
			}

			merged := mergeLiveApplied(old, newCfg, []reconcile.Change{tc.applied})

			assert.Equal(t, tc.new, merged.Cron)
			assert.False(t, merged.DockerEnabled(), "pending teardown field must keep its old value")
		})
	}
}

// liveKindMerge records how mergeLiveApplied treats each BucketLive
// kind. An empty-snapshot entry means the change never alters the
// recorded config, so the merge has nothing to copy.
var liveKindMerge = map[reconcile.ChangeKind]string{
	reconcile.KindPortAdd:                      "services.<svc>.Port/BindIP",
	reconcile.KindPortRemove:                   "services.<svc>.Port/BindIP",
	reconcile.KindPortChange:                   "services.<svc>.Port/BindIP",
	reconcile.KindNetworkAdd:                   "Network",
	reconcile.KindNetworkRemove:                "Network",
	reconcile.KindEnvAdd:                       "Env or services.<svc>.Env",
	reconcile.KindEnvRemove:                    "Env or services.<svc>.Env",
	reconcile.KindEnvChange:                    "Env or services.<svc>.Env",
	reconcile.KindPackageAdd:                   "Packages",
	reconcile.KindPackageRemove:                "Packages",
	reconcile.KindCronAdd:                      "Cron",
	reconcile.KindCronRemove:                   "Cron",
	reconcile.KindCronChange:                   "Cron",
	reconcile.KindTemplateChange:               "services.<svc>.Templates",
	reconcile.KindPathChange:                   "Path",
	reconcile.KindGuestGateChange:              "Guest",
	reconcile.KindServiceExecChange:            "services.<svc>.ExecFunc/ExecArgv",
	reconcile.KindServiceRestartChange:         "services.<svc>.Restart",
	reconcile.KindServiceAfterChange:           "services.<svc>.After",
	reconcile.KindServiceWorkdirChange:         "services.<svc>.WorkDir",
	reconcile.KindServiceUserChange:            "services.<svc>.User",
	reconcile.KindServiceSystemdOverrideChange: "services.<svc>.Systemd",
	reconcile.KindServiceHostnameChange:        "services.<svc>.Hostname",
	reconcile.KindServiceDirectChange:          "services.<svc>.Direct",
	reconcile.KindVolumeChange:                 "Volumes",
	reconcile.KindRepoChange:                   "Repos",
	reconcile.KindCommandsChange:               "Repos",
	reconcile.KindBundleRefresh:                "no snapshot field: synthetic, daemon fingerprint drift",
	reconcile.KindScriptAdd:                    "Files, with every bundle pipe",
	reconcile.KindScriptRemove:                 "Files, with every bundle pipe",
	reconcile.KindScriptChange:                 "Files, with every bundle pipe",
	reconcile.KindOriginChange:                 "Files.Origin, recorded by applyIronProxy",
}

// A new live kind must be added to mergeLiveApplied (or declared
// snapshot-free) or its change is applied but never recorded, so it
// re-diffs on every reconcile.
func TestEveryLiveKindHasMergeHandling(t *testing.T) {
	live := map[reconcile.ChangeKind]bool{}
	for _, k := range reconcile.AllKinds() {
		if k.Bucket() != reconcile.BucketLive {
			continue
		}
		live[k] = true
		_, ok := liveKindMerge[k]
		require.True(t, ok, "live ChangeKind %d missing from liveKindMerge", k)
	}
	for k := range liveKindMerge {
		assert.True(t, live[k], "liveKindMerge lists non-live kind %d", k)
	}
}

// A change that pipes a bundle gives the guest the new config's devm.sh
// and devm.me.sh, so the baseline records them; one that pipes nothing
// leaves the baseline's.
func TestMergeLiveApplied_Files(t *testing.T) {
	old := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("old")}}
	new := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("new")}, Env: map[string]schema.EnvValue{"A": {Literal: "1"}}}

	piped := mergeLiveApplied(old, new, []reconcile.Change{{Kind: reconcile.KindEnvAdd, Key: "A"}})
	assert.Equal(t, []byte("new"), piped.Files.DevmSH)

	notPiped := mergeLiveApplied(old, new, []reconcile.Change{{Kind: reconcile.KindGuestGateChange}})
	assert.Equal(t, []byte("old"), notPiped.Files.DevmSH)
}

// A script change alone is recorded: the baseline takes the approved
// files, so a removed devm.me.sh stops counting as pending.
func TestMergeLiveApplied_ScriptChangeRecordsFiles(t *testing.T) {
	old := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("a"), DevmMeSH: []byte("me")}}
	new := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("a")}}

	merged := mergeLiveApplied(old, new, []reconcile.Change{{Kind: reconcile.KindScriptRemove, Key: "devm.me.sh"}})
	assert.Equal(t, new.Files, merged.Files)
}

// The live merge never records the approved origin: a bundle pipe
// records the new files but keeps the origin the baseline applied, and
// an origin change is recorded by the iron-proxy respawn that applies
// it, so the heal never scopes a credential to an origin nothing
// applied.
func TestMergeLiveApplied_Origin(t *testing.T) {
	gh, gl := "https://github.com/acme/proj.git", "https://gitlab.example.com/acme/proj.git"
	old := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("old"), Origin: &gh}}
	new := schema.Config{Project: schema.Project{Name: "p"}, Files: schema.ConfigFiles{DevmSH: []byte("new"), Origin: &gl}, Env: map[string]schema.EnvValue{"A": {Literal: "1"}}}

	merged := mergeLiveApplied(old, new, []reconcile.Change{{Kind: reconcile.KindEnvAdd, Key: "A"}, {Kind: reconcile.KindOriginChange, Key: "main"}})
	assert.Equal(t, []byte("new"), merged.Files.DevmSH)
	assert.Equal(t, &gh, merged.Files.Origin)
}
