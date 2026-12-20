package host

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mdubb86/devm/internal/wire"
)

func TestCurrentBundleFingerprint_ReadsFromCacheBuild(t *testing.T) {
	cache := NewStateCache()
	cache.SetBuild(wire.Build{Fingerprint: "abc123"})

	got := CurrentBundleFingerprint(cache)

	assert.Equal(t, "abc123", got)
}

func TestCurrentBundleFingerprint_EmptyWhenBuildUnset(t *testing.T) {
	cache := NewStateCache()

	got := CurrentBundleFingerprint(cache)

	assert.Equal(t, "", got, "no build set → empty fingerprint (never drifted)")
}
