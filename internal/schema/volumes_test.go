package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func unmarshalYAML(data []byte, out interface{}) error {
	return yaml.Unmarshal(data, out)
}

func TestVolumes_ValidShape(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{
			"postgres-data": {Path: "/var/lib/postgresql/data"},
			"claude-cache":  {Path: "/home/devm/.cache/claude"},
		},
	}
	require.NoError(t, c.Validate())
}

func TestVolumes_RejectsEmptyName(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{"": {Path: "/data"}},
	}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volumes: name must not be empty")
}

func TestVolumes_RejectsEmptyPath(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{"data": {Path: ""}},
	}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `volumes.data: guest path must not be empty`)
}

func TestVolumes_RejectsRelativePath(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{"data": {Path: "var/lib/data"}},
	}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `volumes.data: guest path "var/lib/data" must be absolute`)
}

func TestVolumes_RejectsPathTraversal(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{"data": {Path: "/var/../etc"}},
	}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `volumes.data: guest path "/var/../etc" must not contain ..`)
}

func TestVolumes_RejectsDuplicateTargetPaths(t *testing.T) {
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{
			"a": {Path: "/data"},
			"b": {Path: "/data"},
		},
	}
	err := c.Validate()
	require.Error(t, err)
	// Name of the later volume in sorted order surfaces the conflict.
	assert.True(t,
		strings.Contains(err.Error(), `volumes.b: guest path "/data" already declared by volume "a"`) ||
			strings.Contains(err.Error(), `volumes.a: guest path "/data" already declared by volume "b"`),
		"got: %s", err.Error(),
	)
}

func TestVolumes_RejectsInvalidName(t *testing.T) {
	// Names must be [a-z0-9][a-z0-9._-]* — mount tag `vol_<name>` and
	// filesystem path segment both must be safe.
	c := Config{
		Project: Project{Name: "p"},
		Volumes: map[string]Volume{"Bad Name!": {Path: "/data"}},
	}
	err := c.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `volumes: name "Bad Name!" must match [a-z0-9][a-z0-9._-]*`)
}

func TestVolumes_RejectsOverlapWithRepoClones(t *testing.T) {
	// Repos are cloned at /home/devm/<label>: "app" is the primary,
	// labelled by the project folder's name, "lib" a secondary
	// labelled by its URL.
	repos := map[string]RepoConfig{
		"app": {},
		"lib": {URL: strPtr("git@github.com:me/lib.git")},
	}
	cases := []struct {
		name   string
		path   string
		macCwd string
		want   string // "" = accepted
	}{
		{"home dir", "/home/devm", "/Users/me/app", `volumes.v: guest path "/home/devm" contains /home/devm, where repos are cloned`},
		{"above home dir", "/home", "/Users/me/app", `volumes.v: guest path "/home" contains /home/devm, where repos are cloned`},
		{"root", "/", "/Users/me/app", `volumes.v: guest path "/" contains /home/devm, where repos are cloned`},
		{"primary clone", "/home/devm/app", "/Users/me/app", `volumes.v: guest path "/home/devm/app" is inside repos.app's clone at "/home/devm/app"`},
		{"inside primary clone", "/home/devm/app/node_modules/", "/Users/me/app", `volumes.v: guest path "/home/devm/app/node_modules/" is inside repos.app's clone at "/home/devm/app"`},
		{"inside secondary clone", "/home/devm/lib/data", "", `volumes.v: guest path "/home/devm/lib/data" is inside repos.lib's clone at "/home/devm/lib"`},
		{"dotfile beside the clones", "/home/devm/.codex", "/Users/me/app", ""},
		{"name sharing a clone's prefix", "/home/devm/appdata", "/Users/me/app", ""},
		{"outside the home dir", "/var/lib/pg", "/Users/me/app", ""},
		{"primary clone, folder unknown", "/home/devm/app", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{
				Project: Project{Name: "p"},
				Repos:   repos,
				Volumes: map[string]Volume{"v": {Path: tc.path}},
			}
			err := c.validateVolumes(tc.macCwd)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
		})
	}
}

func TestVolumes_YAMLRoundTrip(t *testing.T) {
	// Bare scalar shape decodes to Volume.Path with Label/Ignore left nil.
	yamlIn := "project:\n  name: p\nvolumes:\n  pg: /var/lib/pg\n"
	var c Config
	require.NoError(t, unmarshalYAML([]byte(yamlIn), &c))
	assert.Equal(t, "/var/lib/pg", c.Volumes["pg"].Path)
	assert.Nil(t, c.Volumes["pg"].Label)
	assert.Nil(t, c.Volumes["pg"].Ignore)
}

func TestVolume_KnownFields_NewShape(t *testing.T) {
	assert.ElementsMatch(t,
		[]string{"path", "label", "ignore"},
		volumeKnownFields,
	)
}

func TestVolume_UnmarshalYAML_Scalar(t *testing.T) {
	var v Volume
	require.NoError(t, yaml.Unmarshal([]byte(`/home/devm/.claude`), &v))
	assert.Equal(t, "/home/devm/.claude", v.Path)
	assert.Nil(t, v.Label)
	assert.Nil(t, v.Ignore)
}

func TestVolume_UnmarshalYAML_FullShape(t *testing.T) {
	y := `path: /home/devm/.claude
label: claude
ignore:
  - Cache/
`
	var v Volume
	require.NoError(t, yaml.Unmarshal([]byte(y), &v))
	assert.Equal(t, "/home/devm/.claude", v.Path)
	require.NotNil(t, v.Label)
	assert.Equal(t, "claude", *v.Label)
	assert.Equal(t, []string{"Cache/"}, v.Ignore)
}

func TestVolume_UnmarshalYAML_RejectsRepoField(t *testing.T) {
	var v Volume
	err := yaml.Unmarshal([]byte("path: /x\nrepo: {url: g}\n"), &v)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field \"repo\"")
}
