package host

import (
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A project with no repos or volumes has no entries.
func TestProjectWorkspaceEntries_NoMirroredEntries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pcfg := schema.Config{Project: schema.Project{Name: "sewtrue"}}
	assert.Empty(t, projectWorkspaceEntries(identity.Prod, "sewtrue", &pcfg))
}

// A project with a primary repo and a volume has one WorkspaceEntry
// each, with Label/GuestPath/StoragePath populated.
func TestProjectWorkspaceEntries_RepoAndVolume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	url := "https://example.com/app.git"
	primary := true
	pcfg := schema.Config{
		Project: schema.Project{Name: "proj1"},
		Repos: map[string]schema.RepoConfig{
			"main": {URL: &url, Primary: &primary},
		},
		Volumes: map[string]schema.Volume{
			"cache": {Path: "/var/cache/data"},
		},
	}

	got := projectWorkspaceEntries(identity.Prod, "proj1", &pcfg)
	require.Len(t, got, 2)

	byLabel := map[string]WorkspaceEntry{}
	for _, e := range got {
		byLabel[e.Label] = e
	}

	repoEntry, ok := byLabel["app"]
	require.True(t, ok, "expected a %q entry, got %+v", "app", got)
	assert.Equal(t, "proj1", repoEntry.ProjectName)
	assert.Equal(t, "/home/devm/app", repoEntry.GuestPath)
	assert.Equal(t, MirrorMacDir(identity.Prod, "proj1", "app"), repoEntry.StoragePath)

	volEntry, ok := byLabel["data"]
	require.True(t, ok, "expected a %q entry, got %+v", "data", got)
	assert.Equal(t, "/var/cache/data", volEntry.GuestPath)
	assert.Equal(t, MirrorMacDir(identity.Prod, "proj1", "data"), volEntry.StoragePath)
}

// TestProjectWorkspaceEntries_URLNilLabelNilPrimary_FallsBackToProjectID
// pins the one deliberate divergence from BuildEntities' label rules:
// macCwd isn't persisted on StateSnapshot, so a primary repo with
// neither `url:` nor `label:` set falls back to projectID rather than
// the Mac checkout's basename.
func TestProjectWorkspaceEntries_URLNilLabelNilPrimary_FallsBackToProjectID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	pcfg := schema.Config{
		Project: schema.Project{Name: "sewtrue"},
		Repos: map[string]schema.RepoConfig{
			"main": {}, // no url, no label — sole repo is primary by default
		},
	}

	got := projectWorkspaceEntries(identity.Prod, "sewtrue", &pcfg)
	require.Len(t, got, 1)
	assert.Equal(t, "sewtrue", got[0].Label)
	assert.Equal(t, "/home/devm/sewtrue", got[0].GuestPath)
}

// TestProjectWorkspaceEntries_SecondaryRepoOnlyWhenVolumeTrue confirms
// secondary repos are excluded unless they opt in with `volume: true`,
// while the primary is included by default.
func TestProjectWorkspaceEntries_SecondaryRepoOnlyWhenVolumeTrue(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	mainURL := "https://example.com/main.git"
	secURL := "https://example.com/secondary.git"
	primary := true
	volTrue := true
	pcfg := schema.Config{
		Project: schema.Project{Name: "multi"},
		Repos: map[string]schema.RepoConfig{
			"main":      {URL: &mainURL, Primary: &primary},
			"secondary": {URL: &secURL, Volume: &volTrue},
			"excluded":  {URL: &secURL},
		},
	}

	var labels []string
	for _, e := range projectWorkspaceEntries(identity.Prod, "multi", &pcfg) {
		labels = append(labels, e.Label)
	}
	assert.ElementsMatch(t, []string{"main", "secondary"}, labels)
}
