package render

import (
	"regexp"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/shellquote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeviceFor(t *testing.T) {
	assert.Equal(t, "/dev/vdb", DeviceFor(0))
	assert.Equal(t, "/dev/vdd", DeviceFor(2))
}

func TestVolumeMountScript_OrdersOuterFirst(t *testing.T) {
	script := VolumeMountScript([]VolumeMount{
		{Name: "playwright", Device: "/dev/vdb", GuestPath: "/home/devm/.cache/ms-playwright", UUID: "11111111-1111-4111-8111-111111111111"},
		{Name: "cache", Device: "/dev/vdc", GuestPath: "/home/devm/.cache", UUID: "22222222-2222-4222-8222-222222222222"},
	})
	outer := strings.Index(script, "mount -o discard '/dev/vdc' '/home/devm/.cache'\n")
	inner := strings.Index(script, "mount -o discard '/dev/vdb' '/home/devm/.cache/ms-playwright'\n")
	require.NotEqual(t, -1, outer, script)
	require.NotEqual(t, -1, inner, script)
	assert.Less(t, outer, inner, "the outer volume must mount before the one nested in it")
}

func TestVolumeMountScript_QuotesPaths(t *testing.T) {
	path := "/srv/my data"
	script := VolumeMountScript([]VolumeMount{
		{Name: "data", Device: "/dev/vdb", GuestPath: path, UUID: "11111111-1111-4111-8111-111111111111"},
	})
	assert.Contains(t, script, "mount -o discard '/dev/vdb' "+shellquote.Quote(path)+"\n")
	unquoted := regexp.MustCompile(`'[^']*'`).ReplaceAllString(script, "")
	assert.NotContains(t, unquoted, "my data", "the path appears outside single quotes")
}

func TestVolumeMountScript_NoLabel(t *testing.T) {
	script := VolumeMountScript([]VolumeMount{
		{Name: "data", Device: "/dev/vdb", GuestPath: "/srv/data", UUID: "11111111-1111-4111-8111-111111111111"},
	})
	assert.NotContains(t, script, "-L")
	assert.NotContains(t, script, "LABEL=")
}

// TestVolumeMountScript_ReadyDecidesFormat pins that only a disk devm
// never finished setting up is wiped and formatted; a ready disk with
// no filesystem is refused, never formatted.
func TestVolumeMountScript_ReadyDecidesFormat(t *testing.T) {
	m := VolumeMount{Name: "data", Device: "/dev/vdb", GuestPath: "/srv/data", UUID: "11111111-1111-4111-8111-111111111111"}
	fresh := VolumeMountScript([]VolumeMount{m})
	assert.Contains(t, fresh, "wipefs -a '/dev/vdb' >&2\n")
	assert.Contains(t, fresh, "mkfs.ext4 -q -U '11111111-1111-4111-8111-111111111111' '/dev/vdb' >&2\n")
	assert.NotContains(t, fresh, "refusing to format")
	guard := "    if [ \"$fsuuid\" != '11111111-1111-4111-8111-111111111111' ]; then\n" +
		"      printf 'volume %s: disk %s holds a filesystem devm did not create for this volume (UUID %s); refusing to wipe it\\n' 'data' '/dev/vdb' \"$fsuuid\" >&2\n" +
		"      exit 1\n"
	require.Contains(t, fresh, guard)
	assert.Less(t, strings.Index(fresh, guard), strings.Index(fresh, "wipefs"),
		"a foreign filesystem is refused before anything is wiped")
	signature := "      printf 'volume %s: disk %s holds a %s signature devm did not create for this volume; refusing to wipe it\\n' 'data' '/dev/vdb' \"$sig\" >&2\n"
	require.Contains(t, fresh, signature)
	assert.Less(t, strings.Index(fresh, signature), strings.Index(fresh, "wipefs"),
		"a signature without a UUID is refused before anything is wiped")

	m.Ready = true
	ready := VolumeMountScript([]VolumeMount{m})
	assert.NotContains(t, ready, "wipefs")
	assert.NotContains(t, ready, "mkfs")
	assert.Contains(t, ready, "disk %s has no filesystem but devm set it up before; refusing to format it")
	assert.Contains(t, ready, "tune2fs -U '11111111-1111-4111-8111-111111111111' '/dev/vdb' >&2\n")
}

func TestVolumeMountScript_RefusesSymlink(t *testing.T) {
	script := VolumeMountScript([]VolumeMount{
		{Name: "data", Device: "/dev/vdb", GuestPath: "/srv/data", UUID: "11111111-1111-4111-8111-111111111111"},
	})
	refuse := "real=$(realpath -m '/srv/data')\nif [ \"$real\" != '/srv/data' ]; then\n" +
		"  printf 'volume %s: %s resolves to %s; refusing to mount through a symlink\\n' 'data' '/srv/data' \"$real\" >&2\n  exit 1\nfi\n"
	require.Contains(t, script, refuse)
	assert.Less(t, strings.Index(script, refuse), strings.Index(script, "mountpoint -q"),
		"the symlink is refused before anything follows it")
}

// TestVolumeMountScript_NoSubstitutionInTest pins that every command
// substitution is assigned first: inside `[ … ]` its failure would not
// stop the script under set -e.
func TestVolumeMountScript_NoSubstitutionInTest(t *testing.T) {
	for _, ready := range []bool{false, true} {
		script := VolumeMountScript([]VolumeMount{
			{Name: "data", Device: "/dev/vdb", GuestPath: "/srv/data", UUID: "11111111-1111-4111-8111-111111111111", Ready: ready},
		})
		assert.NotRegexp(t, `\[[^\]\n]*\$\(`, script)
		assert.Contains(t, script, "$(", "the scan must see the substitutions it checks")
	}
}

// TestVolumeMountScript_ParentOwners pins who owns the directories the
// script creates above a missing mount path: devm below /home/devm, so
// the guest user can reach its own volumes, and root elsewhere.
func TestVolumeMountScript_ParentOwners(t *testing.T) {
	script := VolumeMountScript([]VolumeMount{
		{Name: "pw", Device: "/dev/vdb", GuestPath: "/home/devm/.cache/ms-playwright", UUID: "11111111-1111-4111-8111-111111111111"},
		{Name: "srv", Device: "/dev/vdc", GuestPath: "/srv/x/y", UUID: "22222222-2222-4222-8222-222222222222"},
	})
	assert.Contains(t, script, "install -d -o devm -g devm '/home/devm/.cache'\n")
	assert.Contains(t, script, "install -d -o devm -g devm '/home/devm/.cache/ms-playwright'\n")
	assert.Contains(t, script, "install -d '/srv'\n")
	assert.Contains(t, script, "install -d '/srv/x'\n")
	assert.Contains(t, script, "install -d -o devm -g devm '/srv/x/y'\n")
	assert.NotContains(t, script, "install -d -o devm -g devm '/srv'\n")
	assert.Contains(t, script, "install -d '/home'\n")
}
