package release

import (
	"context"

	selfupdate "github.com/creativeprojects/go-selfupdate"
)

// releaseAssetFilter matches the devm_v*_darwin_*.tar.gz assets of a
// stable release, excluding pre-releases and recipes-* tags.
const releaseAssetFilter = `^devm_v\d+(\.\d+){0,2}_darwin_(arm64|amd64)\.tar\.gz$`

// NewUpdater constructs a go-selfupdate Updater configured for devm stable
// releases on GitHub, considering only assets releaseAssetFilter matches.
func NewUpdater() (*selfupdate.Updater, error) {
	source, err := selfupdate.NewGitHubSource(selfupdate.GitHubConfig{})
	if err != nil {
		return nil, err
	}
	return selfupdate.NewUpdater(selfupdate.Config{
		Source:  source,
		Filters: []string{releaseAssetFilter},
	})
}

// LatestVersion returns the latest stable release tag for devm, or an
// empty string on any error. It is intentionally silent — the version
// check and the update nudge are informational only.
func LatestVersion(ctx context.Context) string {
	updater, err := NewUpdater()
	if err != nil {
		return ""
	}
	repo := selfupdate.ParseSlug("mdubb86/devm")
	rel, found, err := updater.DetectLatest(ctx, repo)
	if err != nil || !found {
		return ""
	}
	return rel.Version()
}
