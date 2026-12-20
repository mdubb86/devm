package reconcile

import (
	"context"
	"testing"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestComputeRepoChanges_NoChange(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh"},
	}}
	new := old
	assert.Empty(t, computeRepoChanges(old, new))
}

func TestComputeRepoChanges_Add(t *testing.T) {
	old := schema.Config{}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh"},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, KindRepoChange, changes[0].Kind)
	assert.Equal(t, OpAdd, changes[0].Op)
	assert.Equal(t, "main", changes[0].Key)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

func TestComputeRepoChanges_Remove(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh"},
	}}
	new := schema.Config{}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, KindRepoChange, changes[0].Kind)
	assert.Equal(t, OpRemove, changes[0].Op)
	assert.Equal(t, "main", changes[0].Key)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

func TestComputeRepoChanges_URL_Mutate(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh"},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/c.git"), Secret: "gh"},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, KindRepoChange, changes[0].Kind)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "main", changes[0].Key)
	assert.Equal(t, "URL", changes[0].Field)
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
}

func TestComputeRepoChanges_Secret_Mutate(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh"},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("git@example.com:a/b.git"), Secret: "gh2"},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "Secret", changes[0].Field)
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
}

func TestComputeRepoChanges_Label_Mutate(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Label: strPtr("old-label")},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Label: strPtr("new-label")},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "Label", changes[0].Field)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

func TestComputeRepoChanges_Ignore_Mutate(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Ignore: []string{"a/"}},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Ignore: []string{"b/"}},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "Ignore", changes[0].Field)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

func TestComputeRepoChanges_Volume_Toggle(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"docs": {URL: strPtr("u"), Volume: boolPtr(true)},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"docs": {URL: strPtr("u"), Volume: boolPtr(false)},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "Volume", changes[0].Field)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

func TestComputeRepoChanges_Primary_Toggle(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Primary: boolPtr(true)},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u"), Primary: boolPtr(false)},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.Equal(t, OpMutate, changes[0].Op)
	assert.Equal(t, "Primary", changes[0].Field)
	assert.Equal(t, BucketRestartVM, changes[0].Bucket(), "a primary: toggle moves $WORKSPACE, which only a restart provisions")
}

func TestComputeRepoChanges_MultipleFieldsSameRepo(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u1"), Secret: "s1"},
	}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"main": {URL: strPtr("u2"), Secret: "s2"},
	}}
	changes := computeRepoChanges(old, new)
	assert.Len(t, changes, 2)
}

func TestComputeRepoChanges_MultipleSortedDeterministic(t *testing.T) {
	old := schema.Config{Repos: map[string]schema.RepoConfig{"a": {URL: strPtr("a1")}}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{
		"c": {URL: strPtr("c1")},
		"b": {URL: strPtr("b1")},
		"a": {URL: strPtr("a2")},
	}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 3)
	assert.Equal(t, "a", changes[0].Key)
	assert.Equal(t, "b", changes[1].Key)
	assert.Equal(t, "c", changes[2].Key)
}

func TestKindRepoChange_BucketLiveByDefault(t *testing.T) {
	assert.Equal(t, BucketLive, KindRepoChange.Bucket())
}

// TestPrimaryRepoLabelChange_IsRestartBucket pins that adding or
// removing `label:` on the URL-less primary repo — a valid config
// change — is applied by a restart, not live: the primary's label is
// its guest workspace path. The live apply keeps refusing it if it is
// ever handed one, rather than derive a label from nothing (which would
// be "" and move /home/devm itself).
func TestPrimaryRepoLabelChange_IsRestartBucket(t *testing.T) {
	macCwd := t.TempDir()
	parse := func(devmYAML string) schema.Config {
		t.Helper()
		c, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte(devmYAML)})
		require.NoError(t, err)
		return c
	}
	labelled := parse("project:\n  name: p\nrepos:\n  app:\n    label: app\n")
	derived := parse("project:\n  name: p\nrepos:\n  app: {}\n")

	for name, pair := range map[string][2]schema.Config{
		"label removed": {labelled, derived},
		"label added":   {derived, labelled},
	} {
		t.Run(name, func(t *testing.T) {
			var change *Change
			for _, c := range computeRepoChanges(pair[0], pair[1]) {
				if c.Field == "Label" {
					change = &c
				}
			}
			require.NotNil(t, change, "the label change must be diffed")
			assert.Equal(t, BucketRestartVM, change.Bucket())

			err := applyRepoChange(context.Background(), nil, nil, identity.Config{}, "p", "", nil, *change)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "the primary repo is not changed live")
		})
	}
}

// TestPrimaryRepoAddRemove_IsRestartBucket pins the same for adding or
// removing the primary repo itself.
func TestPrimaryRepoAddRemove_IsRestartBucket(t *testing.T) {
	macCwd := t.TempDir()
	none, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte("project:\n  name: p\n")})
	require.NoError(t, err)
	withPrimary, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte("project:\n  name: p\nrepos:\n  app: {}\n")})
	require.NoError(t, err)
	for name, pair := range map[string][2]schema.Config{"added": {none, withPrimary}, "removed": {withPrimary, none}} {
		t.Run(name, func(t *testing.T) {
			changes := computeRepoChanges(pair[0], pair[1])
			require.Len(t, changes, 1)
			assert.Equal(t, BucketRestartVM, changes[0].Bucket())
		})
	}
}

// A secondary repo's label change stays live.
func TestSecondaryRepoLabelChange_StaysLive(t *testing.T) {
	url := "git@example.com:a/lib.git"
	before := schema.Config{Repos: map[string]schema.RepoConfig{"lib": {URL: &url}}}
	after := schema.Config{Repos: map[string]schema.RepoConfig{"lib": {URL: &url, Label: strPtr("libx")}}}
	changes := computeRepoChanges(before, after)
	require.Len(t, changes, 1)
	assert.Equal(t, BucketLive, changes[0].Bucket())
}

// TestPrimaryRepoFieldChanges_AreRestartBucket pins that every change to
// the primary repo is applied by a restart: a live apply refuses a
// URL-less repo, and the primary's fields shape the guest workspace.
// A `primary:` toggle on any repo moves $WORKSPACE, so it restarts too.
func TestPrimaryRepoFieldChanges_AreRestartBucket(t *testing.T) {
	macCwd := t.TempDir()
	parse := func(devmYAML string) schema.Config {
		t.Helper()
		c, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte(devmYAML)})
		require.NoError(t, err)
		return c
	}
	cases := map[string][2]string{
		"volume": {"project:\n  name: p\nrepos:\n  app: {}\n", "project:\n  name: p\nrepos:\n  app:\n    volume: true\n"},
		"ignore": {"project:\n  name: p\nrepos:\n  app:\n    volume: true\n", "project:\n  name: p\nrepos:\n  app:\n    volume: true\n    ignore: [node_modules]\n"},
		"primary": {
			"project:\n  name: p\nrepos:\n  app:\n    url: git@example.com:a/app.git\n    primary: true\n  lib:\n    url: git@example.com:a/lib.git\n",
			"project:\n  name: p\nrepos:\n  app:\n    url: git@example.com:a/app.git\n  lib:\n    url: git@example.com:a/lib.git\n    primary: true\n",
		},
	}
	for name, pair := range cases {
		t.Run(name, func(t *testing.T) {
			changes := computeRepoChanges(parse(pair[0]), parse(pair[1]))
			require.NotEmpty(t, changes)
			for _, c := range changes {
				assert.Equal(t, BucketRestartVM, c.Bucket(), "%s %s.%s", name, c.Key, c.Field)
			}
		})
	}
}

// TestRepoChanges_PrimaryIsDecidedByTheSchema pins that the diff marks a
// change as the primary repo's by schema.PrimaryRepoName over the whole
// repos map — the one derivation of "the primary" — and Bucket() follows
// that mark.
func TestRepoChanges_PrimaryIsDecidedByTheSchema(t *testing.T) {
	url := "git@example.com:a/app.git"
	old := schema.Config{Repos: map[string]schema.RepoConfig{"app": {URL: &url, Primary: boolPtr(true)}}}
	new := schema.Config{Repos: map[string]schema.RepoConfig{"app": {URL: &url, Primary: boolPtr(true), Ignore: []string{"x"}}}}
	changes := computeRepoChanges(old, new)
	require.Len(t, changes, 1)
	assert.True(t, changes[0].PrimaryRepo)
	assert.Equal(t, "app", schema.PrimaryRepoName(new.Repos))
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
}
