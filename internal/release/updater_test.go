package release

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The updater considers only the darwin tarballs of a stable release.
func TestReleaseAssetFilter(t *testing.T) {
	re := regexp.MustCompile(releaseAssetFilter)
	for _, name := range []string{
		"devm_v0.35.0_darwin_arm64.tar.gz",
		"devm_v1.2_darwin_amd64.tar.gz",
		"devm_v3_darwin_arm64.tar.gz",
	} {
		assert.True(t, re.MatchString(name), name)
	}
	for _, name := range []string{
		"devm_v0.35.0-rc1_darwin_arm64.tar.gz",
		"devm_v0.35.0_linux_arm64.tar.gz",
		"devm_v0.35.0_darwin_arm64.zip",
		"recipes-2026.12.01.tar.gz",
		"checksums.txt",
	} {
		assert.False(t, re.MatchString(name), name)
	}
}
