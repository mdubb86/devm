package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/scriptfile"
	"gopkg.in/yaml.v3"
)

// ErrNoConfig means dir has no devm.yaml at all. Callers that treat
// "not in a project" as a benign mode (e.g. `devm status` daemon-only
// output) must match on this sentinel — any other Load error means a
// devm.yaml exists but is unreadable or invalid, and must be surfaced,
// not swallowed as "no project here".
var ErrNoConfig = errors.New("no devm.yaml")

// strictDecode runs yaml.v3 with KnownFields(true) so ANY unknown key
// — top-level, nested, or deeply nested — hard-fails with a yaml-native
// error. Complements the friendlier CheckUnknownKeys pass above (which
// fires first and covers the common top-level + project + network typos
// with nicer messages), and closes the gap that pass leaves for nested
// blocks (services.<name>.*, base_image.*, etc.).
func strictDecode(data []byte, into any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(into); err != nil {
		return err
	}
	return nil
}

// ReadFiles reads devm.yaml, devm.me.yaml, devm.sh and devm.me.sh from
// dir. Returns ErrNoConfig if devm.yaml is absent.
func ReadFiles(dir string) (schema.ConfigFiles, error) {
	var f schema.ConfigFiles
	var present bool
	var err error
	if f.DevmYAML, present, err = ReadOptional(filepath.Join(dir, "devm.yaml")); err != nil {
		return schema.ConfigFiles{}, err
	}
	if !present {
		return schema.ConfigFiles{}, fmt.Errorf("%w in %s", ErrNoConfig, dir)
	}
	for _, file := range []struct {
		name string
		into *[]byte
	}{
		{"devm.me.yaml", &f.MeYAML},
		{"devm.sh", &f.DevmSH},
		{"devm.me.sh", &f.DevmMeSH},
	} {
		if *file.into, _, err = ReadOptional(filepath.Join(dir, file.name)); err != nil {
			return schema.ConfigFiles{}, err
		}
	}
	return f, nil
}

// Load reads the project's config files from dir and parses them
// (Parse).
func Load(dir string) (schema.Config, error) {
	f, err := ReadFiles(dir)
	if err != nil {
		return schema.Config{}, err
	}
	return Parse(dir, f)
}

// Parse validates devm.yaml and devm.me.yaml from f, deep-merges them,
// and validates the result, for the project whose Mac working directory
// is dir. The function names come from f's devm.sh and devm.me.sh. dir
// is used to name files in errors, to check path-relative config
// against the host filesystem and to derive labels; the config files
// in dir are never read, so the daemon can parse approved copies while
// the working copies say something else.
func Parse(dir string, f schema.ConfigFiles) (schema.Config, error) {
	basePath := filepath.Join(dir, "devm.yaml")
	if f.DevmYAML == nil {
		return schema.Config{}, fmt.Errorf("%w in %s", ErrNoConfig, dir)
	}
	if err := schema.CheckUnknownKeys(f.DevmYAML); err != nil {
		return schema.Config{}, fmt.Errorf("%s: %w", basePath, err)
	}
	var base schema.Config
	if err := strictDecode(f.DevmYAML, &base); err != nil {
		return schema.Config{}, fmt.Errorf("parse %s: %w", basePath, err)
	}
	// Functions must be populated before any Validate call: Validate
	// checks every repos.<name>.commands and services.<name>.exec
	// function reference against this set.
	funcs, err := ParseFunctions(f.DevmSH, f.DevmMeSH)
	if err != nil {
		return schema.Config{}, err
	}
	base.Functions = funcs
	if err := base.Validate(); err != nil {
		return schema.Config{}, fmt.Errorf("%s: %w", basePath, err)
	}

	overridePath := filepath.Join(dir, "devm.me.yaml")
	var override schema.ConfigOverride
	if f.MeYAML != nil {
		if err := schema.CheckUnknownKeys(f.MeYAML); err != nil {
			return schema.Config{}, fmt.Errorf("%s: %w", overridePath, err)
		}
		if err := strictDecode(f.MeYAML, &override); err != nil {
			return schema.Config{}, fmt.Errorf("parse %s: %w", overridePath, err)
		}
	}

	merged, err := Merge(base, override)
	if err != nil {
		return schema.Config{}, fmt.Errorf("merge: %w", err)
	}
	// Validate against the project root so path-relative config
	// (volumes, labels) can be checked against the host filesystem.
	if err := merged.ValidateWithRoot(dir); err != nil {
		return schema.Config{}, fmt.Errorf("merged config: %w", err)
	}
	// ResolveEnv: expand $WORKSPACE in cfg.Env + services[*].env values,
	// reject reserved keys and unknown $VAR references, inject WORKSPACE
	// + DEVM_SIDE. All downstream consumers (templates, EnvArgs,
	// PersistentEnv, kit-env render) read the resolved cfg.Env.
	//
	// $WORKSPACE expands to the primary repo's GUEST path (e.g.
	// /home/devm/<label>) — NOT the Mac cwd. Under mutagen-volumes the
	// guest no longer mirrors the Mac's absolute path; every place
	// $WORKSPACE surfaces is a guest-side context (devm.sh's install()/
	// startup(), service envs) so it must resolve to a path the guest can
	// chdir into. Repo-less projects fall back to /home/devm.
	workspace := merged.PrimaryGuestPath(dir)
	if workspace == "" {
		workspace = schema.GuestHomeDir
	}
	if err := schema.ResolveEnv(&merged, workspace); err != nil {
		return schema.Config{}, fmt.Errorf("resolve env: %w", err)
	}
	merged.Files = f
	return merged, nil
}

// ReadProjectName returns the project name Load would produce —
// devm.yaml's project.name, replaced by devm.me.yaml's when that sets
// one — checked against the project-name rules Load applies, without
// decoding or validating anything else. The CLI uses it
// to identify the project on entry, and `devm stop` / `devm teardown`
// rely on it to act on a project whose config no longer loads.
// Returns ErrNoConfig if devm.yaml is absent.
func ReadProjectName(dir string) (string, error) {
	basePath := filepath.Join(dir, "devm.yaml")
	name, present, err := readProjectNameField(basePath)
	if err != nil {
		return "", err
	}
	if !present {
		return "", fmt.Errorf("%w in %s", ErrNoConfig, dir)
	}
	if name == nil || *name == "" {
		return "", fmt.Errorf("%s: missing project.name", basePath)
	}
	namePath := basePath
	overridePath := filepath.Join(dir, "devm.me.yaml")
	override, _, err := readProjectNameField(overridePath)
	if err != nil {
		return "", err
	}
	if override != nil {
		name, namePath = override, overridePath
	}
	if err := (schema.Project{Name: *name}).Validate(); err != nil {
		return "", fmt.Errorf("%s: %w", namePath, err)
	}
	return *name, nil
}

// readProjectNameField decodes only project.name from path. present
// reports whether the file exists; a nil name means it does not set
// project.name.
func readProjectNameField(path string) (name *string, present bool, err error) {
	body, present, err := ReadOptional(path)
	if err != nil || !present {
		return nil, present, err
	}
	var probe struct {
		Project struct {
			Name *string `yaml:"name"`
		} `yaml:"project"`
	}
	if err := yaml.Unmarshal(body, &probe); err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", path, err)
	}
	return probe.Project.Name, true, nil
}

// ErrRefusedConfigFile is what every refusal to read a config file
// unwraps to (*NotRegularFileError, *ConfigFileTooLargeError): a
// condition of the file the user can fix, not a failure of devm.
var ErrRefusedConfigFile = errors.New("config file refused")

// MaxConfigFileBytes caps a config file devm reads. Real config files
// are a few KiB and the largest devm.sh scripts tens of KiB; 1 MiB is
// far past any of them, and bounds what one read can pull into the
// daemon from a file the guest can write through the config sync.
const MaxConfigFileBytes = 1 << 20

// ConfigFileTooLargeError means a config file is over MaxConfigFileBytes.
type ConfigFileTooLargeError struct {
	Path  string
	Limit int
}

func (e *ConfigFileTooLargeError) Error() string {
	return fmt.Sprintf("%s is over %d bytes; devm reads config files of at most that size — shrink it", e.Path, e.Limit)
}

func (e *ConfigFileTooLargeError) Unwrap() error { return ErrRefusedConfigFile }

// NotRegularFileError means a config file's directory entry is not a
// regular file: a symlink, a directory, a FIFO or a device. devm reads
// only regular files there. The config files sync both ways with the
// guest, so a link would let the guest point a config name at another
// file in the folder (a .env, .git/config) and have the daemon read it,
// and show it for approval, under the config file's name.
type NotRegularFileError struct {
	Path string
	Mode fs.FileMode
}

func (e *NotRegularFileError) Error() string {
	kind := "not a regular file"
	switch {
	case e.Mode&fs.ModeSymlink != 0:
		kind = "a symlink"
	case e.Mode.IsDir():
		kind = "a directory"
	}
	return fmt.Sprintf("%s is %s; devm reads only regular files for its config — replace it with a regular file", e.Path, kind)
}

func (e *NotRegularFileError) Unwrap() error { return ErrRefusedConfigFile }

// ReadOptional reads one of the project's optional config files
// (devm.me.yaml, devm.sh, devm.me.sh — and devm.yaml where its absence
// has a meaning of its own). present is false only when no directory
// entry exists at path. An entry that is not a regular file is a
// *NotRegularFileError, one over MaxConfigFileBytes a
// *ConfigFileTooLargeError (both ErrRefusedConfigFile), and one that
// cannot be read is an error, so a
// broken config file is never mistaken for an absent one. Every reader
// of these files goes through here so they all agree on what "absent"
// means.
func ReadOptional(path string) (body []byte, present bool, err error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, &NotRegularFileError{Path: path, Mode: fi.Mode()}
	}
	// O_NOFOLLOW and the check on the opened file close the window in
	// which the entry could be swapped for a link or a FIFO after the
	// Lstat; O_NONBLOCK keeps a FIFO swapped in from blocking the open.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if !ofi.Mode().IsRegular() {
		return nil, false, &NotRegularFileError{Path: path, Mode: ofi.Mode()}
	}
	if ofi.Size() > MaxConfigFileBytes {
		return nil, false, &ConfigFileTooLargeError{Path: path, Limit: MaxConfigFileBytes}
	}
	// The size is checked again on what is read: the file can grow
	// between the stat and the read.
	body, err = io.ReadAll(io.LimitReader(f, MaxConfigFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(body) > MaxConfigFileBytes {
		return nil, false, &ConfigFileTooLargeError{Path: path, Limit: MaxConfigFileBytes}
	}
	return body, true, nil
}

// LoadFunctions reads devm.sh and devm.me.sh from dir and returns their
// function names (ParseFunctions). Missing files are skipped.
//
// Also used by the daemon-side propose validator: a bare strictDecode +
// Validate on devm.yaml leaves Config.Functions empty, which then trips
// validateFunctionReferences on every function reference. Callers that
// validate a devm.yaml against the on-disk .sh files populate
// Config.Functions from here first.
func LoadFunctions(dir string) ([]string, error) {
	devmSH, _, err := ReadOptional(filepath.Join(dir, "devm.sh"))
	if err != nil {
		return nil, err
	}
	devmMeSH, _, err := ReadOptional(filepath.Join(dir, "devm.me.sh"))
	if err != nil {
		return nil, err
	}
	return ParseFunctions(devmSH, devmMeSH)
}

// ParseFunctions returns the sorted, deduplicated union of top-level
// function names defined in devm.sh and devm.me.sh. A nil argument is
// an absent file. The slice is empty, not nil, when no file is present
// or none defines a function.
func ParseFunctions(devmSH, devmMeSH []byte) ([]string, error) {
	set := map[string]struct{}{}
	for _, file := range []struct {
		name string
		body []byte
	}{{"devm.sh", devmSH}, {"devm.me.sh", devmMeSH}} {
		if file.body == nil {
			continue
		}
		found, err := scriptfile.Parse(file.body)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", file.name, err)
		}
		for _, f := range found {
			set[f] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}
