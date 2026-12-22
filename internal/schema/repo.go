package schema

import (
	"fmt"

	"github.com/mdubb86/devm/internal/scriptfile"
	"gopkg.in/yaml.v3"
)

// RepoConfig declares a git repo devm clones onto its own volume image
// at cold-start. Used at top level (Config.Repos, keyed by repo name).
type RepoConfig struct {
	// URL is the git clone URL. Nil at top level means "derive from
	// `git remote get-url origin` in Mac cwd." Nil for a secondary is
	// a validation error (secondaries must declare URL explicitly).
	URL *string `yaml:"url,omitempty"`

	// Secret names an entry in the devm secret store. Iron-proxy
	// substitutes __DEVM_SECRET_<name>__ in the Authorization header
	// at clone time.
	Secret string `yaml:"secret,omitempty"`

	// Label names the repo's guest directory, /home/devm/<label>.
	Label *string `yaml:"label,omitempty"`

	// Primary marks this repo as the project's primary workspace.
	Primary *bool `yaml:"primary,omitempty"`

	// Size caps the repo's volume image, whole GiB written "<N>G".
	// Nil means DefaultVolumeSizeGiB.
	Size *string `yaml:"size,omitempty"`

	// Commands lists the devm.sh/devm.me.sh function names runnable
	// against this repo via `run <name>`.
	Commands []string `yaml:"commands,omitempty"`
}

var repoKnownFields = []string{"url", "secret", "label", "primary", "size", "commands"}

// Volume is a per-project persistent store on its own volume image.
type Volume struct {
	// Path is the absolute guest mount point. Required.
	Path string
	// Size caps the volume image, whole GiB written "<N>G". Nil means
	// DefaultVolumeSizeGiB.
	Size *string
}

var volumeKnownFields = []string{"path", "size"}

// DefaultVolumeSizeGiB is the cap of a repo or volume image with no
// `size:`.
const DefaultVolumeSizeGiB = 10

// ParseVolumeSize parses a repo or volume `size:` ("20G") into bytes.
func ParseVolumeSize(s string) (int64, error) {
	n, err := parseGibibytes(s)
	if err != nil {
		return 0, fmt.Errorf("size %q: %v, e.g. \"20G\"", s, err)
	}
	return int64(n) << 30, nil
}

// CapBytes returns the volume image's cap in bytes.
func (v Volume) CapBytes() int64 { return capBytes(v.Size) }

// CapBytes returns the repo's volume image cap in bytes.
func (r RepoConfig) CapBytes() int64 { return capBytes(r.Size) }

// capBytes panics on an unparseable size: Config.Validate refuses one,
// so reaching it here means an unvalidated config.
func capBytes(size *string) int64 {
	if size == nil {
		return DefaultVolumeSizeGiB << 30
	}
	n, err := ParseVolumeSize(*size)
	if err != nil {
		panic(fmt.Sprintf("schema: unvalidated size: %v", err))
	}
	return n
}

// UnmarshalYAML decodes either the scalar shape (bare guest path) or the
// mapping shape (`{path: ..., size: ...}`). Rejects unknown keys in the
// mapping shape.
func (v *Volume) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		v.Path = node.Value
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("volume must be a string (guest path) or a mapping (line %d)", node.Line)
	}
	if err := rejectUnknownYAMLKeys(node, "volume", volumeKnownFields); err != nil {
		return err
	}
	type raw struct {
		Path string  `yaml:"path"`
		Size *string `yaml:"size,omitempty"`
	}
	var r raw
	if err := node.Decode(&r); err != nil {
		return err
	}
	v.Path = r.Path
	v.Size = r.Size
	return nil
}

// UnmarshalYAML on RepoConfig enforces unknown-key rejection.
func (r *RepoConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("repo must be a mapping (line %d)", node.Line)
	}
	if err := rejectUnknownYAMLKeys(node, "repo", repoKnownFields); err != nil {
		return err
	}
	type raw struct {
		URL      *string  `yaml:"url,omitempty"`
		Secret   string   `yaml:"secret,omitempty"`
		Label    *string  `yaml:"label,omitempty"`
		Primary  *bool    `yaml:"primary,omitempty"`
		Size     *string  `yaml:"size,omitempty"`
		Commands []string `yaml:"commands,omitempty"`
	}
	var raw2 raw
	if err := node.Decode(&raw2); err != nil {
		return err
	}
	r.URL = raw2.URL
	r.Secret = raw2.Secret
	r.Label = raw2.Label
	r.Primary = raw2.Primary
	r.Size = raw2.Size
	r.Commands = raw2.Commands
	return nil
}

// validateCommands checks every entry in r.Commands matches
// scriptfile.FunctionNameRE. Iteration is over the list as declared —
// order in the YAML is preserved and any error names the offending
// entry directly.
func (r RepoConfig) validateCommands() error {
	for _, name := range r.Commands {
		if err := scriptfile.ValidateFunctionName(name); err != nil {
			return fmt.Errorf("command %q: %w", name, err)
		}
	}
	return nil
}
