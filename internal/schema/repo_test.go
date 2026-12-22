package schema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestVolume_UnknownKey_Rejected(t *testing.T) {
	src := `
foo:
  path: /x
  bogus: 1
`
	var got map[string]Volume
	err := yaml.Unmarshal([]byte(src), &got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
}

func TestRepoConfig_KnownFields_NewShape(t *testing.T) {
	assert.ElementsMatch(t,
		[]string{"url", "secret", "label", "primary", "size", "commands"},
		repoKnownFields,
	)
}

func TestRepoConfig_UnmarshalYAML_FullShape(t *testing.T) {
	y := `url: git@github.com:me/foo.git
secret: github
label: myproject
primary: true
size: 20G
`
	var r RepoConfig
	require.NoError(t, yaml.Unmarshal([]byte(y), &r))
	require.NotNil(t, r.URL)
	assert.Equal(t, "git@github.com:me/foo.git", *r.URL)
	assert.Equal(t, "github", r.Secret)
	require.NotNil(t, r.Label)
	assert.Equal(t, "myproject", *r.Label)
	require.NotNil(t, r.Primary)
	assert.True(t, *r.Primary)
	require.NotNil(t, r.Size)
	assert.Equal(t, "20G", *r.Size)
}

func TestRepoConfig_UnmarshalYAML_RejectsBranch(t *testing.T) {
	var r RepoConfig
	err := yaml.Unmarshal([]byte("branch: main\nsecret: github\n"), &r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field \"branch\"")
}

func TestRepoConfig_UnmarshalYAML_RejectsUnknown(t *testing.T) {
	var r RepoConfig
	err := yaml.Unmarshal([]byte("wat: yes\nsecret: github\n"), &r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field \"wat\"")
}

func TestVolumeSize_Parse(t *testing.T) {
	for in, want := range map[string]int64{"1G": 1 << 30, "20G": 20 << 30, "20GiB": 20 << 30, "20GB": 20 << 30} {
		got, err := ParseVolumeSize(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"0G", "1.5G", "20", "20M", ""} {
		_, err := ParseVolumeSize(in)
		assert.Error(t, err, "%q", in)
	}
}

func TestVolume_CapBytesDefault(t *testing.T) {
	assert.Equal(t, int64(10<<30), Volume{Path: "/data"}.CapBytes())
	assert.Equal(t, int64(10<<30), RepoConfig{}.CapBytes())
	assert.Equal(t, int64(3<<30), Volume{Path: "/data", Size: strPtr("3G")}.CapBytes())
	assert.Equal(t, int64(4<<30), RepoConfig{Size: strPtr("4G")}.CapBytes())
}

// A removed volume key is refused with what replaced it.
func TestVolume_RejectsLabelAndIgnore(t *testing.T) {
	for key, want := range map[string]string{
		"label: x":    `unknown field "label" at volume (line 2) — ` + "`volumes.<name>.label` was removed — a volume is named by its key under `volumes:`, and mounted at its `path`",
		"ignore: [a]": `unknown field "ignore" at volume (line 2) — ` + "`volumes.<name>.ignore` was removed — a volume lives only in the guest, so nothing syncs to filter",
	} {
		var v Volume
		err := yaml.Unmarshal([]byte("path: /x\n"+key+"\n"), &v)
		require.Error(t, err, key)
		assert.Equal(t, want, err.Error())
	}
}

// A removed repo key is refused with what replaced it; another unknown
// key still lists the valid ones.
func TestRepo_RejectsVolumeAndIgnore(t *testing.T) {
	for key, want := range map[string]string{
		"volume: true": `unknown field "volume" at repo (line 2) — ` + "`repos.<name>.volume` was removed — every repo is on its own volume image now",
		"ignore: [a]":  `unknown field "ignore" at repo (line 2) — ` + "`repos.<name>.ignore` was removed — a repo lives only in the guest, as its own checkout, so nothing syncs to filter",
	} {
		var r RepoConfig
		err := yaml.Unmarshal([]byte("secret: github\n"+key+"\n"), &r)
		require.Error(t, err, key)
		assert.Equal(t, want, err.Error())
	}
	var r RepoConfig
	err := yaml.Unmarshal([]byte("secret: github\nlabels: x\n"), &r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field "labels" at repo (line 2) — valid: url, secret, label, primary, size, commands`)
}
