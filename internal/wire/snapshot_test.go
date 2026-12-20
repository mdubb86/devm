package wire

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Snapshot sidecars on disk hold these values, so a change strands
// every sidecar already written.
func TestSnapshotSource_Constants(t *testing.T) {
	assert.Equal(t, SnapshotSource("cli"), SnapshotSourceCLI)
	assert.Equal(t, SnapshotSource("on_stop"), SnapshotSourceOnStop)
	assert.Equal(t, SnapshotSource("on_teardown"), SnapshotSourceOnTeardown)
	assert.Equal(t, SnapshotSource("cron"), SnapshotSourceCron)
	assert.Equal(t, SnapshotSource("unknown"), SnapshotSourceUnknown)
}
