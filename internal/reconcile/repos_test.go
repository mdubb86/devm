package reconcile

import (
	"testing"

	"github.com/mdubb86/devm/internal/config"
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
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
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
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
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
	assert.Equal(t, BucketRestartVM, changes[0].Bucket())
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

// TestPrimaryRepoAddRemove_IsRestartBucket pins that adding or removing
// the URL-less primary repo is diffed and applied by a restart.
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

// TestPrimaryRepoFieldChanges_AreRestartBucket pins that a label change
// on the URL-less primary repo, and a `primary:` toggle, are diffed and
// applied by a restart.
func TestPrimaryRepoFieldChanges_AreRestartBucket(t *testing.T) {
	macCwd := t.TempDir()
	parse := func(devmYAML string) schema.Config {
		t.Helper()
		c, err := config.Parse(macCwd, schema.ConfigFiles{DevmYAML: []byte(devmYAML)})
		require.NoError(t, err)
		return c
	}
	cases := map[string][2]string{
		"label": {"project:\n  name: p\nrepos:\n  app: {}\n", "project:\n  name: p\nrepos:\n  app:\n    label: work\n"},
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
