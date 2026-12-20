package host

import (
	"context"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/reconcile"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInProcessAllowlistSetter_SetsTheAuthorityOnly proves the
// reconcile-path adapter sets the policy authority without acquiring
// any ProjectLocks lock (a reconcile already holds the project's for
// the ApplyLive call this adapter is reached from, so a second
// acquisition would deadlock), and leaves the baseline alone: the
// reconcile records the network change with the rest of the
// reconcile once all of it succeeded, as declared, without the hosts
// egress derives.
func TestInProcessAllowlistSetter_SetsTheAuthorityOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	orig := policyAuthority
	policyAuthority = NewPolicyAuthority()
	defer func() { policyAuthority = orig }()

	seededCfg := schema.Config{Project: schema.Project{Name: "proj1"}}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj1", StateSnapshot{Cfg: seededCfg}))

	err := inProcessAllowlistSetter{}.SetAllowlist(context.Background(), "proj1", schema.Config{
		Project: schema.Project{Name: "proj1"},
		Docker:  &schema.DockerConfig{Enabled: true},
		Network: schema.Network{Allow: []schema.AllowEntry{{Host: "example.com"}, {Host: "api.github.com"}}},
	})
	require.NoError(t, err)

	got := policyAuthority.allowlistFor("proj1")
	assert.Equal(t, []string{"example.com", "api.github.com"}, got[:2])
	assert.Contains(t, got, "registry-1.docker.io")

	snap, err := ReadStateSnapshot(identity.Prod, "proj1")
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, seededCfg, snap.Cfg, "the setter does not write the baseline")
}

// A live network.allow edit gives the policy the same allowlist an
// iron-proxy spawn does (egressPolicy): network.allow, Docker Hub's
// hosts when docker is on, and the hosts the repos clone from. Without
// the repo hosts the guest's git traffic to its own repo is refused.
func TestApplyLive_NetworkChangeKeepsTheRepoHosts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	orig := policyAuthority
	policyAuthority = NewPolicyAuthority()
	defer func() { policyAuthority = orig }()

	origin := "https://github.com/acme/proj.git"
	cfg := schema.Config{
		Project: schema.Project{Name: "proj"},
		Files:   schema.ConfigFiles{Origin: &origin},
		Docker:  &schema.DockerConfig{Enabled: true},
		Network: schema.Network{Allow: []schema.AllowEntry{{Host: "api.example.com"}}},
		Repos: map[string]schema.RepoConfig{
			"main": {Secret: "gh"},
			"lib":  {URL: strPtr("git@gitlab.example.com:acme/lib.git"), Secret: "gl"},
		},
	}
	require.NoError(t, WriteStateSnapshot(identity.Prod, "proj", StateSnapshot{Cfg: cfg}))

	err := reconcile.ApplyLive(context.Background(), nil, "proj", []reconcile.Change{{Kind: reconcile.KindNetworkAdd, Key: "api.example.com", New: "api.example.com"}},
		cfg, nil, t.TempDir(), t.TempDir(), nil, nil, nil, nil, nil, identity.Prod, inProcessAllowlistSetter{}, nil)
	require.NoError(t, err)

	got := policyAuthority.allowlistFor("proj")
	assert.Contains(t, got, "api.example.com")
	assert.Contains(t, got, "registry-1.docker.io")
	assert.Contains(t, got, "github.com")
	assert.Contains(t, got, "gitlab.example.com")
}
