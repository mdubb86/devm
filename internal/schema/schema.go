package schema

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/projectdir"
	"gopkg.in/yaml.v3"
)

// DefaultDiskSizeGB is the virtual disk size (in GB) baked into the
// devm-base image and the floor for a per-project `disk:` override.
// The base image's root filesystem is grown to this during the base
// build; every project VM clones it. tart disks are sparse, so a
// larger ceiling costs nothing on the host until the guest writes to
// it. tart disk resize is grow-only, so overrides below this are
// rejected.
const DefaultDiskSizeGB = 32

// DefaultMemoryMB and DefaultCPU are devm's defaults: the memory (in
// MB) and virtual CPU count every VM gets when its config sets no
// `memory:` or `cpu:`. devm sets them on each start, so they are the
// same for every VM whatever it was cloned from.
const (
	DefaultMemoryMB = 4096
	DefaultCPU      = 4
)

// SecretRef is the in-memory representation of a YAML `!secret <name>`
// tagged value. Resolved to a literal at iron-proxy spawn time by
// reading <name> from the on-disk secret store
// (identity.Config.SecretsDir()).
type SecretRef struct {
	Name string
}

// rejectUnknownYAMLKeys returns an error naming the first key in node
// (a MappingNode) whose name is not in known. Used by types with a
// custom UnmarshalYAML — yaml.v3's decoder-level KnownFields(true)
// does not propagate through node.Decode calls inside UnmarshalYAML,
// so each such type has to enforce its own known-key check to catch
// typos. `kind` names the type for the error message
// (`unknown field %q at <kind>`).
func rejectUnknownYAMLKeys(node *yaml.Node, kind string, known []string) error {
	set := make(map[string]bool, len(known))
	for _, k := range known {
		set[k] = true
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if !set[key] {
			return fmt.Errorf(
				"unknown field %q at %s (line %d) — valid: %s",
				key, kind, node.Content[i].Line, strings.Join(known, ", "))
		}
	}
	return nil
}

// EnvValue is either a literal string or a SecretRef. devm.yaml's
// env: map decodes to map[string]EnvValue.
type EnvValue struct {
	Literal string     // populated when Secret == nil
	Secret  *SecretRef // populated when the YAML value used !secret tag
}

// UnmarshalYAML decodes either a plain scalar or a !secret-tagged
// scalar into an EnvValue.
func (e *EnvValue) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag == "!secret" {
		e.Secret = &SecretRef{Name: node.Value}
		return nil
	}
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("env value: expected scalar or !secret, got %v", node.Kind)
	}
	e.Literal = node.Value
	return nil
}

// MarshalYAML encodes an EnvValue as the same on-wire format that
// UnmarshalYAML reads: a plain scalar for literals, a !secret-tagged
// scalar for secrets. This makes yaml.Marshal(cfg) produce YAML that
// round-trips through yaml.Unmarshal(&cfg) without error — required
// for snapshot storage.
func (e EnvValue) MarshalYAML() (interface{}, error) {
	if e.Secret != nil {
		return &yaml.Node{
			Kind:  yaml.ScalarNode,
			Tag:   "!secret",
			Value: e.Secret.Name,
		}, nil
	}
	return e.Literal, nil
}

// IsSecret reports whether this env value is a secret reference.
func (e EnvValue) IsSecret() bool { return e.Secret != nil }

// TokenFor returns the deterministic opaque token devm uses to mark
// a secret in workload env. Same secret name → same token across
// process lifetimes so iron-proxy restarts don't strand stale tokens
// in the VM's env.
func TokenFor(secretName string) string {
	return fmt.Sprintf("__DEVM_SECRET_%s__", secretName)
}

// Render returns the value to emit into a systemd Environment= line
// or any other env-rendering context: the literal string, or the
// opaque token form for a SecretRef.
func (e EnvValue) Render() string {
	if e.Secret != nil {
		return TokenFor(e.Secret.Name)
	}
	return e.Literal
}

// volumeNameRE matches valid volume names. Enforced at load time
// because names become the mount tag suffix (`vol_<name>`) and a
// filesystem path segment; both need to be safe.
var volumeNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// validateVolumes checks the top-level Volumes map. Emitted errors
// name the offending volume key so users see exactly which entry to
// fix.
func (c Config) validateVolumes(macCwd string) error {
	if len(c.Volumes) == 0 {
		return nil
	}
	// Sort for deterministic error messages under Go's random map order.
	names := make([]string, 0, len(c.Volumes))
	for n := range c.Volumes {
		names = append(names, n)
	}
	sort.Strings(names)

	// First: name/path shape checks per entry.
	for _, name := range names {
		if name == "" {
			return fmt.Errorf("volumes: name must not be empty")
		}
		if !volumeNameRE.MatchString(name) {
			return fmt.Errorf(`volumes: name %q must match [a-z0-9][a-z0-9._-]*`, name)
		}
		path := c.Volumes[name].Path
		if path == "" {
			return fmt.Errorf("volumes.%s: guest path must not be empty", name)
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf(`volumes.%s: guest path %q must be absolute`, name, path)
		}
		if strings.Contains(path, "..") {
			return fmt.Errorf(`volumes.%s: guest path %q must not contain ..`, name, path)
		}
	}

	// Second: cross-entry uniqueness of guest paths. Two volumes on
	// the same guest target would collide at mount time.
	byPath := map[string]string{}
	for _, name := range names {
		path := c.Volumes[name].Path
		if prior, ok := byPath[path]; ok {
			// Report the pair in name-sorted order — deterministic
			// message regardless of which name Go's iterator saw first.
			return fmt.Errorf(`volumes.%s: guest path %q already declared by volume %q`, name, path, prior)
		}
		byPath[path] = name
	}

	// Third: no overlap with a repo clone. Every repo is cloned at
	// GuestHomeDir/<label>, so a volume at GuestHomeDir or above it
	// would sync over every clone, and one at a clone or inside it
	// would sync over that repo's files. A URL-nil primary's label
	// comes from the Mac cwd; with macCwd unknown (plain Validate)
	// that one clone path is skipped.
	repoNames := make([]string, 0, len(c.Repos))
	for n := range c.Repos {
		repoNames = append(repoNames, n)
	}
	sort.Strings(repoNames)
	for _, name := range names {
		vp := filepath.Clean(c.Volumes[name].Path)
		if isPathWithin(GuestHomeDir, vp) {
			return fmt.Errorf(`volumes.%s: guest path %q contains %s, where repos are cloned`,
				name, c.Volumes[name].Path, GuestHomeDir)
		}
		for _, repoName := range repoNames {
			r := c.Repos[repoName]
			if r.Label == nil && r.URL == nil && macCwd == "" {
				continue
			}
			clone := filepath.Join(GuestHomeDir, r.ResolveLabel(macCwd))
			if isPathWithin(vp, clone) {
				return fmt.Errorf(`volumes.%s: guest path %q is inside repos.%s's clone at %q`,
					name, c.Volumes[name].Path, repoName, clone)
			}
		}
	}
	return nil
}

// isPathWithin reports whether path is dir or lies under it. Both are
// clean absolute paths.
func isPathWithin(path, dir string) bool {
	if path == dir || dir == "/" {
		return true
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

type Template struct {
	Source string `yaml:"source"`
	Output string `yaml:"output"`
	// Sudo escalates the installer to root when writing DEST. Default
	// false: the installer runs as the guest user (devm) and writes the
	// file devm-owned. Set true for /etc, /usr, /var — anywhere the guest
	// user can't write. Without sudo:true a failed write is a loud
	// cold-start error rather than a silent sudo fallback.
	Sudo bool `yaml:"sudo,omitempty"`
}

func (t Template) Validate() error {
	if t.Source == "" {
		return fmt.Errorf("template.source is required")
	}
	if t.Output == "" {
		return fmt.Errorf("template.output is required")
	}
	// Source must stay inside the project root. After filepath.Clean,
	// any traversal manifests as a leading "..". An absolute source
	// path also escapes the project root.
	cleaned := filepath.Clean(t.Source)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("template.source %q: path traversal or absolute path not allowed", t.Source)
	}
	// Output must be absolute (lands inside the sandbox).
	if !filepath.IsAbs(t.Output) {
		return fmt.Errorf("template.output %q must be an absolute path", t.Output)
	}
	return nil
}

type Service struct {
	// Port is the sandbox-side listen port. Set via `port: 80` in
	// devm.yaml. Polymorphic with BindIP via custom YAML
	// (un)marshaling: writing `port: "0.0.0.0:80"` populates both
	// Port=80 AND BindIP="0.0.0.0" from a single field.
	Port int `yaml:"-"`

	// BindIP is the host-side interface for this service's port
	// mapping. Populated from the IP component of `port: "IP:PORT"`
	// in devm.yaml. When empty, the mapping binds to 127.0.0.1
	// (default; localhost-only). Setting "0.0.0.0" exposes the port
	// on all host interfaces — useful when other devices on the LAN
	// need to reach the service.
	BindIP string `yaml:"-"`

	Hostname string `yaml:"hostname,omitempty"`
	// Direct routes this service directly to the VM's IP instead of
	// through the daemon's guest-origin listener. For raw-TCP / non-HTTP
	// services (e.g. Postgres). Requires a hostname.
	Direct bool `yaml:"direct,omitempty"`

	// ExposeHost, when true, opts the service's hostname into devm's
	// shared LAN dispatcher (0.0.0.0:42000). Only valid when Hostname
	// is set — Service.Validate rejects otherwise. Independent of
	// Direct (direct:true on LAN is a future release).
	ExposeHost bool `yaml:"expose_host,omitempty"`

	Env       map[string]EnvValue `yaml:"env,omitempty"`
	Templates []Template          `yaml:"templates,omitempty"`

	// Tart-era service execution fields. Systemd is mutually exclusive
	// with the declarative fields (ExecFunc/ExecArgv, Restart, After,
	// WorkDir, User).
	//
	// ExecFunc is set when the YAML `exec:` source was a scalar
	// string — a devm.sh/devm.me.sh function name, validated against
	// Config.Functions. ExecArgv is set when the source was a
	// sequence — a literal argv run with no shell. Exactly one is
	// populated by Service.UnmarshalYAML; both empty means the
	// service declares no process (routing-only or systemd-managed).
	ExecFunc string   `yaml:"-"`
	ExecArgv []string `yaml:"-"`
	WorkDir  string   `yaml:"workdir,omitempty"`
	Restart  string   `yaml:"restart,omitempty"`
	After    []string `yaml:"after,omitempty"`
	User     string   `yaml:"user,omitempty"`
	Systemd  string   `yaml:"systemd,omitempty"`
}

// serviceYAML is the on-the-wire shape. `port` and `exec` are
// yaml.Node fields so each can decode polymorphically: `port` as
// either int or string, `exec` as either a scalar (function name) or
// a sequence (literal argv).
type serviceYAML struct {
	Port       yaml.Node           `yaml:"port,omitempty"`
	Hostname   string              `yaml:"hostname,omitempty"`
	Direct     bool                `yaml:"direct,omitempty"`
	ExposeHost bool                `yaml:"expose_host,omitempty"`
	Env        map[string]EnvValue `yaml:"env,omitempty"`
	Templates  []Template          `yaml:"templates,omitempty"`
	Exec       yaml.Node           `yaml:"exec,omitempty"`
	WorkDir    string              `yaml:"workdir,omitempty"`
	Restart    string              `yaml:"restart,omitempty"`
	After      []string            `yaml:"after,omitempty"`
	User       string              `yaml:"user,omitempty"`
	Systemd    string              `yaml:"systemd,omitempty"`
}

// serviceKnownFields lists the yaml keys serviceYAML accepts. Kept in
// sync with the tags on serviceYAML above; enforced by
// TestService_KnownFieldsMatchStruct so it never drifts.
var serviceKnownFields = []string{
	"port", "hostname", "direct", "expose_host", "env", "templates",
	"exec", "workdir", "restart", "after", "user", "systemd",
}

// UnmarshalYAML implements polymorphic decoding for the `port` field:
//   - int form: `port: 80` → Port=80, BindIP=""
//   - string form: `port: "0.0.0.0:80"` → Port=80, BindIP="0.0.0.0"
//
// Also rejects unknown keys. yaml.v3's KnownFields(true) at the decoder
// level does NOT propagate through custom UnmarshalYAML using
// node.Decode, so services would silently accept typos like
// `services.api.replicaz: 3` without this explicit check.
func (s *Service) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		if err := rejectUnknownYAMLKeys(node, "service", serviceKnownFields); err != nil {
			return err
		}
	}
	var raw serviceYAML
	if err := node.Decode(&raw); err != nil {
		return err
	}
	s.Hostname = raw.Hostname
	s.Direct = raw.Direct
	s.ExposeHost = raw.ExposeHost
	s.Env = raw.Env
	s.Templates = raw.Templates
	s.WorkDir = raw.WorkDir
	s.Restart = raw.Restart
	s.After = raw.After
	s.User = raw.User
	s.Systemd = raw.Systemd
	if err := s.decodeExecNode(raw.Exec); err != nil {
		return err
	}
	return s.decodePortNode(raw.Port)
}

// decodeExecNode populates exactly one of ExecFunc/ExecArgv from the
// `exec:` YAML node, based on its shape:
//   - scalar (`exec: build`): a devm.sh/devm.me.sh function name → ExecFunc
//   - sequence (`exec: [/bin/foo, bar]`): literal argv → ExecArgv
func (s *Service) decodeExecNode(n yaml.Node) error {
	switch n.Kind {
	case 0:
		return nil // no exec set
	case yaml.ScalarNode:
		var fn string
		if err := n.Decode(&fn); err != nil {
			return fmt.Errorf("exec: %w", err)
		}
		s.ExecFunc = fn
		return nil
	case yaml.SequenceNode:
		var argv []string
		if err := n.Decode(&argv); err != nil {
			return fmt.Errorf("exec: %w", err)
		}
		s.ExecArgv = argv
		return nil
	default:
		return fmt.Errorf("exec: must be a function name (string) or an argv list")
	}
}

func (s *Service) decodePortNode(n yaml.Node) error {
	if n.Kind == 0 {
		return nil // no port set
	}
	// Try int decode first (the common case).
	var asInt int
	if err := n.Decode(&asInt); err == nil {
		s.Port = asInt
		return nil
	}
	// Fall back to string "IP:PORT".
	var asStr string
	if err := n.Decode(&asStr); err != nil {
		return fmt.Errorf("port: must be an integer or an \"IP:PORT\" string")
	}
	ip, portStr, ok := strings.Cut(asStr, ":")
	if !ok {
		return fmt.Errorf("port %q: string form must be \"IP:PORT\"", asStr)
	}
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("port %q: %q is not a valid IP address (note: IPv6 not currently supported — use IPv4)", asStr, ip)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("port %q: %q is not an integer", asStr, portStr)
	}
	s.Port = port
	s.BindIP = ip
	return nil
}

// MarshalYAML round-trips Service back to its polymorphic on-the-wire
// shape: emits `port: N` (int) when BindIP is empty, `port: "IP:N"`
// (string) when BindIP is set. Snapshots must round-trip so the diff
// machinery sees the same shape the user wrote.
func (s Service) MarshalYAML() (interface{}, error) {
	out := struct {
		Port       interface{}         `yaml:"port,omitempty"`
		Hostname   string              `yaml:"hostname,omitempty"`
		Direct     bool                `yaml:"direct,omitempty"`
		ExposeHost bool                `yaml:"expose_host,omitempty"`
		Env        map[string]EnvValue `yaml:"env,omitempty"`
		Templates  []Template          `yaml:"templates,omitempty"`
		Exec       interface{}         `yaml:"exec,omitempty"`
		WorkDir    string              `yaml:"workdir,omitempty"`
		Restart    string              `yaml:"restart,omitempty"`
		After      []string            `yaml:"after,omitempty"`
		User       string              `yaml:"user,omitempty"`
		Systemd    string              `yaml:"systemd,omitempty"`
	}{
		Hostname:   s.Hostname,
		Direct:     s.Direct,
		ExposeHost: s.ExposeHost,
		Env:        s.Env,
		Templates:  s.Templates,
		WorkDir:    s.WorkDir,
		Restart:    s.Restart,
		After:      s.After,
		User:       s.User,
		Systemd:    s.Systemd,
	}
	if s.Port != 0 {
		if s.BindIP == "" {
			out.Port = s.Port
		} else {
			out.Port = fmt.Sprintf("%s:%d", s.BindIP, s.Port)
		}
	}
	switch {
	case s.ExecFunc != "":
		out.Exec = s.ExecFunc
	case len(s.ExecArgv) > 0:
		out.Exec = s.ExecArgv
	}
	return out, nil
}

// ResolveBind returns the host bind IP for this service's port mapping.
// Returns "127.0.0.1" when no bind was specified (default).
func (s Service) ResolveBind() string {
	if s.BindIP == "" {
		return "127.0.0.1"
	}
	return s.BindIP
}

func (s Service) Validate() error {
	if s.ExposeHost && s.Hostname == "" {
		return fmt.Errorf("expose_host: true requires hostname on service")
	}
	if s.Hostname != "" && !strings.HasSuffix(s.Hostname, ".test") {
		return fmt.Errorf("service.hostname: must end in .test (got %q)", s.Hostname)
	}
	if strings.Contains(s.Hostname, "*") {
		if err := validateWildcardHostname(s.Hostname); err != nil {
			return err
		}
	}
	if s.Hostname == "host.test" || strings.HasSuffix(s.Hostname, ".host.test") {
		return fmt.Errorf("service.hostname %q: host.test is reserved for mac_services", s.Hostname)
	}
	if s.Direct && s.Hostname == "" {
		return fmt.Errorf("direct: true requires a hostname")
	}
	if s.BindIP != "" && s.Port == 0 {
		return fmt.Errorf("port bind interface requires a sandbox port")
	}
	if s.Port == 0 && s.ExecFunc == "" && len(s.ExecArgv) == 0 && s.Systemd == "" {
		return fmt.Errorf("service must define a port, exec, or systemd")
	}

	// systemd override is mutually exclusive with declarative fields.
	if s.Systemd != "" {
		if s.ExecFunc != "" || len(s.ExecArgv) > 0 || s.Restart != "" || len(s.After) > 0 ||
			s.WorkDir != "" || s.User != "" {
			return fmt.Errorf("service.systemd is mutually exclusive with exec/restart/after/workdir/user")
		}
	}

	// restart enum.
	switch s.Restart {
	case "", "no", "on-failure", "always":
		// ok
	default:
		return fmt.Errorf("service.restart: must be one of: no, on-failure, always (got %q)", s.Restart)
	}

	for i, t := range s.Templates {
		if err := t.Validate(); err != nil {
			return fmt.Errorf("templates[%d]: %w", i, err)
		}
	}
	return nil
}

// validateWildcardHostname accepts exactly one TLS-style leading
// wildcard label ("*.<rest>") and nothing else. Rest must itself be at
// least two labels (the glob label consumes one, the `.test` suffix
// consumes one, and we need one more between them so bare "*.test"
// doesn't register as a universal catch-all). Only the one leading
// `*.` may contain a `*`; embedded, partial-label, or multi-label
// globs are refused. Called only when s.Hostname already contains a
// `*` and has been accepted by the `.test` suffix check.
func validateWildcardHostname(hostname string) error {
	if !strings.HasPrefix(hostname, "*.") {
		return fmt.Errorf("service.hostname %q: wildcard must be a single leading `*.` label", hostname)
	}
	rest := hostname[len("*."):]
	if strings.Contains(rest, "*") {
		return fmt.Errorf("service.hostname %q: wildcard must be a single leading `*.` label (no further `*` allowed)", hostname)
	}
	// After stripping `*.` and the `.test` suffix at least one label
	// must remain — otherwise the wildcard would be "*.test", a
	// universal catch-all for every project's `.test` traffic.
	stem := strings.TrimSuffix(rest, ".test")
	if stem == rest || stem == "" {
		return fmt.Errorf("service.hostname %q: wildcard needs at least one label between `*.` and `.test`", hostname)
	}
	return nil
}

type Project struct {
	Name string `yaml:"name"`
}

func (p Project) Validate() error {
	if p.Name == "" {
		return fmt.Errorf("project.name is required")
	}
	// name is used as both the devm-owned identity namespace (a path
	// component under the runtime dir) and the literal Tart VM handle, so
	// it must be free of whitespace and path-escape characters.
	if strings.ContainsAny(p.Name, " \t\n\r") {
		return fmt.Errorf("project.name %q: whitespace not allowed", p.Name)
	}
	if strings.ContainsAny(p.Name, "/\\") || strings.Contains(p.Name, "..") {
		return fmt.Errorf("project.name %q: '/', '\\', and '..' not allowed", p.Name)
	}
	if err := syncname.CheckName(p.Name); err != nil {
		return fmt.Errorf("project.name %q cannot name the project's mutagen sessions: %w", p.Name, err)
	}
	if ReservedProjectIDs[p.Name] {
		return fmt.Errorf("project.name %q collides with a devm-internal storage dir — pick another name", p.Name)
	}
	return nil
}

// CheckUnknownKeys scans raw devm.yaml bytes for keys that aren't
// part of the schema and returns an error listing them. Catches the
// silent-failure class where a user mistypes a key or pastes an
// example from an old version, and is the only signal a user gets for a
// key that was removed in a newer devm — there is no per-key migration
// pointer.
//
// Checks top-level keys + project-block + network-block keys. Per-service
// shape has more legitimate variation (kit-passthrough fields could grow)
// so it's not validated here.
//
// Must be kept in sync with Config's yaml tags by hand — Config has no
// custom UnmarshalYAML (adding one would swallow strictDecode's
// KnownFields(true) for every nested block; see
// internal/config/load.go).
var topLevelKnownFields = []string{
	"project", "base_image", "docker", "network", "env",
	"services", "snapshots", "cron", "path", "packages", "disk", "memory", "cpu",
	"swap", "volumes", "repos", "guest", "mac_services", "peer_services",
	"ssh",
}

var knownDockerFields = []string{"enabled", "buildCache"}

func CheckUnknownKeys(data []byte) error {
	knownProject := []string{
		"name", "proxy",
	}
	knownNetwork := []string{
		"allow",
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil // typed unmarshal will surface the parse error
	}
	// Collect errors from every scope — don't return on the first.
	// A cross-version migration surfaces its full delta in one run.
	var errs []error
	if err := rejectUnknown(raw, topLevelKnownFields, "top-level"); err != nil {
		errs = append(errs, err)
	}
	if proj, ok := raw["project"].(map[string]any); ok {
		if err := rejectUnknown(proj, knownProject, "project"); err != nil {
			errs = append(errs, err)
		}
	}
	if net, ok := raw["network"].(map[string]any); ok {
		if err := rejectUnknown(net, knownNetwork, "network"); err != nil {
			errs = append(errs, err)
		}
	}
	// base_image: is retained as a top-level key for YAML compatibility
	// but must NOT have any children — the Tart image pipeline replaces
	// per-project image config. Any child here is a typo.
	if bi, ok := raw["base_image"].(map[string]any); ok {
		if err := rejectUnknown(bi, nil, "base_image"); err != nil {
			errs = append(errs, err)
		}
	}
	if g, ok := raw["guest"].(map[string]any); ok {
		if err := rejectUnknown(g, []string{"propose", "passthrough"}, "guest"); err != nil {
			errs = append(errs, err)
		}
	}
	if d, ok := raw["docker"].(map[string]any); ok {
		if err := rejectUnknown(d, knownDockerFields, "docker"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removedTopLevelKeys names top-level keys that existed in older
// devm schemas and were removed. Pre-fix, migrating a devm.yaml
// across versions meant one error-per-run of `devm validate`: fix
// one key, re-run, discover the next. Hinting at the replacement
// here collapses that iteration.
var removedTopLevelKeys = map[string]string{
	"install":     "`install:` was removed — provision from `devm.sh` (sourced by `repos`) instead",
	"startup":     "`startup:` was removed — provision from `devm.sh` (sourced by `repos`) instead",
	"scripts":     "`scripts:` was removed — inline into `devm.sh` instead",
	"mounts":      "`mounts:` was removed — use `repos:` for workspace sync and `volumes:` for named caches",
	"masks":       "`masks:` was removed — mutagen-backed `repos:` eliminates the Mac/guest file collisions it papered over",
	"config_lock": "`config_lock:` was removed — the `devm approve` gate (see `devm approve --help`) replaces it",
}

// rejectUnknown returns an error listing every unknown key in m —
// not just the first — so a migration surfaces its full delta on
// one pass instead of forcing one error-per-fix iteration. Returns
// nil when every key is known. scope names the containing block in
// error messages (e.g. "top-level", "project").
func rejectUnknown(m map[string]any, known []string, scope string) error {
	knownSet := make(map[string]bool, len(known))
	for _, k := range known {
		knownSet[k] = true
	}
	// Deterministic order so repeated runs produce stable output
	// and tests can assert on fixed strings.
	unknown := make([]string, 0, len(m))
	for k := range m {
		if !knownSet[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	var errs []error
	for _, k := range unknown {
		// Removed-key hints only apply at the top-level scope,
		// where the removal happened.
		if scope == "top-level" {
			if hint, ok := removedTopLevelKeys[k]; ok {
				errs = append(errs, fmt.Errorf("unknown field %q at %s — %s", k, scope, hint))
				continue
			}
		}
		if len(known) == 0 {
			errs = append(errs, fmt.Errorf("unknown field %q at %s — this block accepts no fields", k, scope))
		} else {
			errs = append(errs, fmt.Errorf("unknown field %q at %s — valid: %s", k, scope, strings.Join(known, ", ")))
		}
	}
	return errors.Join(errs...)
}

// BaseImage is kept for YAML compatibility (the base_image: key is still
// recognized so old configs don't get an "unknown field" error before the
// user can migrate). It has no fields — Tart images are configured via
// the image pipeline, not per-project YAML flags.
type BaseImage struct{}

// AllowEntry is one entry in network.allow. It is written in YAML as
// either a bare host string (reachable, no secret injection) or a mapping
// {host, secrets} (reachable, and the named secrets may be substituted for
// that host). The secret name joins to a `!secret` env value elsewhere.
//
// Host may carry a path pattern after the hostname —
// "release-assets.githubusercontent.com/github-production-release-asset/834082440/*"
// — which scopes reachability to matching request paths (iron-proxy
// allowlist `rules`; a pattern ending "/*" matches the subtree, anything
// else is an exact segment-wise glob). Without a path the whole host is
// reachable. Secret injection scope is always the host part alone: the
// path gates reachability, never widens or narrows where secrets go.
type AllowEntry struct {
	Host    string
	Secrets []string
}

// HostPart returns the hostname portion of Host, without any path pattern.
func (a AllowEntry) HostPart() string {
	if i := strings.IndexByte(a.Host, '/'); i >= 0 {
		return a.Host[:i]
	}
	return a.Host
}

// PathPattern returns the path pattern portion of Host ("/..." inclusive
// of the leading slash), or "" for a whole-host entry.
func (a AllowEntry) PathPattern() string {
	if i := strings.IndexByte(a.Host, '/'); i >= 0 {
		return a.Host[i:]
	}
	return ""
}

// UnmarshalYAML accepts a scalar host or a {host, secrets} mapping.
func (a *AllowEntry) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		a.Host = node.Value
		return nil
	}
	if node.Kind == yaml.MappingNode {
		var raw struct {
			Host    string   `yaml:"host"`
			Secrets []string `yaml:"secrets"`
		}
		if err := node.Decode(&raw); err != nil {
			return err
		}
		if raw.Host == "" {
			return fmt.Errorf("network.allow entry: host is required")
		}
		a.Host = raw.Host
		a.Secrets = raw.Secrets
		return nil
	}
	return fmt.Errorf("network.allow entry: expected host string or {host, secrets} mapping")
}

type Network struct {
	Allow []AllowEntry `yaml:"allow,omitempty"`
}

// validate checks each allow entry's host/path shape. The path pattern
// is matched by iron-proxy against req.URL.Path only, so query and
// fragment characters in a pattern would silently never match — reject
// them here instead of letting the entry ship dead.
func (n Network) validate() error {
	for i, e := range n.Allow {
		if e.Host == "" {
			return fmt.Errorf("network.allow[%d]: host is required", i)
		}
		if strings.Contains(e.Host, "://") {
			return fmt.Errorf("network.allow[%d]: %q: scheme prefix not allowed — write the bare host", i, e.Host)
		}
		if e.HostPart() == "" {
			return fmt.Errorf("network.allow[%d]: %q: host part is empty", i, e.Host)
		}
		p := e.PathPattern()
		if p == "" {
			continue
		}
		if p == "/" {
			return fmt.Errorf("network.allow[%d]: %q: trailing slash with no path pattern — drop it for the whole host, or add a pattern like /dl/*", i, e.Host)
		}
		if strings.ContainsAny(p, "?") {
			return fmt.Errorf("network.allow[%d]: %q: query strings never participate in path matching — drop everything from '?'", i, e.Host)
		}
		if strings.ContainsAny(p, "#") {
			return fmt.Errorf("network.allow[%d]: %q: fragments never participate in path matching — drop everything from '#'", i, e.Host)
		}
	}
	return nil
}

// Domains is the reachability list: every allow entry's host, in order.
func (n Network) Domains() []string {
	out := make([]string, 0, len(n.Allow))
	for _, e := range n.Allow {
		out = append(out, e.Host)
	}
	return out
}

// SecretHosts maps each secret name to the sorted, de-duplicated set of
// hosts that named it across allow entries — the injection scope union.
func (n Network) SecretHosts() map[string][]string {
	sets := map[string]map[string]bool{}
	for _, e := range n.Allow {
		for _, s := range e.Secrets {
			if sets[s] == nil {
				sets[s] = map[string]bool{}
			}
			// Host part only: iron-proxy secret rules are host-based,
			// and a path-scoped entry must not leak its path pattern
			// into the injection scope.
			sets[s][e.HostPart()] = true
		}
	}
	out := make(map[string][]string, len(sets))
	for s, hostSet := range sets {
		hosts := make([]string, 0, len(hostSet))
		for h := range hostSet {
			hosts = append(hosts, h)
		}
		sort.Strings(hosts)
		out[s] = hosts
	}
	return out
}

// DockerConfig holds the docker-feature knobs. A nil *DockerConfig on
// Config means the feature is off entirely; an Enabled=false block is
// equivalent to nil (handled by Config.DockerEnabled).
type DockerConfig struct {
	// Enabled turns the docker feature on. false ⇒ docker off; the
	// other fields of this block are ignored.
	Enabled bool `yaml:"enabled"`

	// BuildCache optionally sizes the dedicated BuildKit cache volume
	// (e.g. "6G" or "15%" of disk). nil ⇒ the devm default. Validated
	// via ParseSizeOrPercent at Config.Validate time.
	BuildCache *string `yaml:"buildCache,omitempty"`
}

// ConfigFiles holds the bytes of a project's four config files:
// devm.yaml, devm.me.yaml, devm.sh and devm.me.sh. A nil field is a file
// that is absent; DevmYAML is required.
type ConfigFiles struct {
	DevmYAML []byte
	MeYAML   []byte
	DevmSH   []byte
	DevmMeSH []byte
	// Origin is the project folder's git `origin` URL as approved with
	// these files: the URL of a `repos:` entry with no `url:`. The guest
	// can rewrite the folder's .git/config, so nothing reads the live
	// origin to route a credential; `devm approve` records it, and start
	// and reconcile refuse while the live one differs. nil when the
	// files declare no such entry, or the folder had no origin.
	Origin *string
}

type Config struct {
	Project   Project   `yaml:"project"`
	BaseImage BaseImage `yaml:"base_image,omitempty"`

	// Docker configures the first-class docker feature: devm installs
	// Docker Engine via the upstream get.docker.com script, registers
	// devm-runc-shim as the default OCI runtime so containers trust
	// iron-proxy's CA transparently, gates the bridge-CIDR host→container
	// reachability rule in the cfg-derived egress enforcement, and adds
	// Docker Hub hosts to the effective allowlist. nil ⇒ docker off.
	// Toggling Enabled on/off requires teardown.
	Docker *DockerConfig `yaml:"docker,omitempty"`

	// Swap optionally overrides the guest's swap size, e.g. "16G" or
	// "30%" (percent of RAM). nil ⇒ default of "50%" of RAM. Validated
	// via ParseSizeOrPercent at Config.Validate time; the concrete byte
	// count is resolved against the chosen memory at VM-create time.
	Swap *string `yaml:"swap,omitempty"`

	Network   Network              `yaml:"network,omitempty"`
	Env       map[string]EnvValue  `yaml:"env,omitempty"`
	Services  OrderedMap[Service]  `yaml:"services,omitempty"`
	Snapshots OrderedMap[Snapshot] `yaml:"snapshots,omitempty"`

	// Cron maps a devm.sh function name to a five-field cron expression;
	// each entry becomes a systemd timer in the guest.
	Cron map[string]string `yaml:"cron,omitempty"`

	// Volumes are per-project named persistent stores. Each key is a
	// volume name; each value is the guest mount path. Data lives on
	// the Mac side under
	// ~/Library/Application Support/<daemon>/<projectID>/<label>/
	// and survives `devm teardown`. See docs/superpowers/specs/
	// 2026-08-01-persistent-volumes-design.md.
	Volumes map[string]Volume `yaml:"volumes,omitempty"`

	// Repos declares the project's git repos to hydrate at cold-start,
	// keyed by name. A nil/empty map means the project has no repo —
	// utility VMs that only run tools. Exactly one entry may set
	// Primary to mark the primary workspace repo.
	Repos map[string]RepoConfig `yaml:"repos,omitempty"`

	// Packages is a list of apt package names installed automatically
	// via `apt-get install -y` during Tart VM provisioning.
	Packages []string `yaml:"packages,omitempty"`

	// Path is a list of directories prepended to PATH inside the
	// sandbox. Reaches all four executable entrypoints (install,
	// startup foreground, startup background, interactive shell) via
	// the same /etc/environment fan-out as cfg.Env.
	//
	// Final PATH shape inside the sandbox:
	//   <Path[0]>:<Path[1]>:...:/opt/devm/scripts:<system PATH>
	//
	// User entries win precedence over devm-internal scripts AND over
	// container defaults. Substitution: $WORKSPACE (or ${WORKSPACE})
	// expands to repoRoot at config load time. $$ → literal $. Any
	// other $VAR reference is an error. Entries must be absolute
	// (start with / or $WORKSPACE); empty entries and `~` expansion
	// are rejected.
	//
	// Bucket: LIVE — same as cfg.Env. New shells pick up the new
	// PATH on next `devm shell`; running shells don't.
	Path []string `yaml:"path,omitempty"`

	// Disk optionally overrides the VM's virtual disk size, e.g. "64G".
	// Units are gigabytes with a G/GB suffix; the magnitude must be a
	// positive integer of at least DefaultDiskSizeGB. nil = base image
	// default (DefaultDiskSizeGB). The disk is grown from the base
	// clone at create time and tart resize is grow-only, so changing
	// this field recreates the VM (teardown bucket).
	Disk *string `yaml:"disk,omitempty"`

	// Memory optionally overrides the VM's RAM, e.g. "8G", "16G".
	// nil = DefaultMemoryMB. Applied via `tart set --memory` at VM
	// start; a change reconciles as BucketRestartVM.
	Memory *string `yaml:"memory,omitempty"`

	// Cpu optionally overrides the VM's virtual CPU count.
	// nil = DefaultCPU. Applied via `tart set --cpu` at VM start; a
	// change reconciles as BucketRestartVM.
	Cpu *int `yaml:"cpu,omitempty"`

	// Functions is the sorted, deduplicated union of top-level function
	// names declared in devm.sh and devm.me.sh at the project root.
	// Populated by config.Load; ignored on YAML (un)marshal via the "-" tag.
	Functions []string `yaml:"-"`

	// Files are the bytes this config was parsed from (config.Parse).
	// The guest can rewrite the working copies of all four files, so
	// whatever devm takes from them after parsing (the devm.sh and
	// devm.me.sh the guest bundle ships, a template whose source is one
	// of them) comes from these bytes: the approved ones for an approved
	// config, the applied ones for a baseline.
	Files ConfigFiles `yaml:"-"`

	// Guest gates the requests the guest's devm may send to the
	// daemon. Both sub-fields default to true; set to
	// false to block a request class entirely. The daemon rejects
	// a guest request whose gate is off with 403 so a guest agent
	// sees a real error, not a silent no-op.
	Guest Guest `yaml:"guest,omitempty"`

	// MacServices declares Mac loopback ports this project's VM may
	// reach. Guest URL shape: <name>.host.test:<port>. Each name is a
	// DNS label used only for logs and URLs; the port is the
	// authorization. nil = none declared.
	MacServices []*MacService `yaml:"mac_services,omitempty"`

	// PeerServices declares cooperating devm projects this VM may
	// reach by their native hostnames (*.<project>.test). Grants
	// reach to every hostname that peer project declares; finer-grained
	// scoping is out of scope. nil = none declared.
	PeerServices []*PeerService `yaml:"peer_services,omitempty"`

	// SSH lists Mac ssh config aliases the guest may reach through the
	// per-project devm-jump. Each alias is resolved via `ssh -G` on the
	// Mac at apply time; the resolved HostName/Port/User is what the
	// guest's ssh config carries. Nil = feature disabled for this project.
	SSH *[]string `yaml:"ssh,omitempty"`
}

// Guest gates capabilities exposed to the guest's devm. Each field is optional; a nil field means the default
// (true). Only two request classes exist right now — propose and
// passthrough — because those are the two things the guest can ask the
// daemon to do on the Mac side that a human would care about
// authorizing.
type Guest struct {
	// Propose controls whether `devm propose` may signal devm.yaml /
	// devm.sh / devm.me.yaml / devm.me.sh edits from the guest.
	// Nil ⇒ true.
	Propose *bool `yaml:"propose,omitempty"`

	// Passthrough controls whether `devm passthrough <duration> --reason ...`
	// may register a passthrough-window request pending human
	// approval on the Mac side. Nil ⇒ true.
	Passthrough *bool `yaml:"passthrough,omitempty"`
}

// DockerEnabled reports whether the docker feature is turned on. A
// nil Docker block means off; an explicit Enabled=false means off.
func (c Config) DockerEnabled() bool {
	return c.Docker != nil && c.Docker.Enabled
}

// GuestProposeAllowed reports whether `devm propose` is enabled for
// this project. Defaults to true when Guest.Propose is unset.
func (c *Config) GuestProposeAllowed() bool {
	if c.Guest.Propose == nil {
		return true
	}
	return *c.Guest.Propose
}

// GuestPassthroughAllowed reports whether `devm passthrough` is
// enabled for this project. Defaults to true when Guest.Passthrough
// is unset.
func (c *Config) GuestPassthroughAllowed() bool {
	if c.Guest.Passthrough == nil {
		return true
	}
	return *c.Guest.Passthrough
}

// MacService declares a Mac loopback port this project's VM may
// reach. Guest URL shape: <Name>.host.test:<Port>. Name is a DNS
// label used only for logs / URLs; Port is the authorization.
type MacService struct {
	Name string `yaml:"name"`
	Port int    `yaml:"port"`
}

// PeerService declares another devm project this VM may reach by
// its native hostname (*.<Project>.test). Grants reach to every
// hostname that project declares; finer-grained scoping is out of
// scope (see spec).
type PeerService struct {
	Project string `yaml:"project"`
}

// ParseDiskSize parses a `disk:` value like "64G", "64GB", or "64GiB"
// into an integer number of gigabytes. Exported so reconcile /
// vm-start can call it after Config.Validate has guaranteed
// parseability.
func ParseDiskSize(s string) (int, error) {
	n, err := parseGibibytes(s)
	if err != nil {
		return 0, fmt.Errorf("disk: %q: %v, e.g. \"64G\"", s, err)
	}
	return n, nil
}

// ParseMemorySize parses a `memory:` value like "8G", "64GB", or
// "8GiB" into an integer number of megabytes. The suffix is required
// and case-insensitive; the magnitude must be a positive integer.
// Exported for use in internal/reconcile after Config.Validate has
// guaranteed parseability at load time.
func ParseMemorySize(s string) (int, error) {
	n, err := parseGibibytes(s)
	if err != nil {
		return 0, fmt.Errorf("memory: %q: %v, e.g. \"8G\"", s, err)
	}
	return n * 1024, nil
}

// Systemd unit-name prefixes devm generates for cron entries and
// snapshot timers. The install-time orphan cleanup deletes any such unit
// whose entry is no longer declared.
const (
	CronUnitPrefix     = "devm-cron-"
	SnapshotUnitPrefix = "devm-snapshot-"
)

// ReservedServicePrefixes are service-name prefixes owned by devm's own
// guest units. A service name is its systemd unit name, so a user service
// under one of these would overwrite or be deleted alongside devm's units.
// gdevm- is the guest binary's former name: install.sh removes
// gdevm-serve.service on every run.
var ReservedServicePrefixes = []string{"devm-", "gdevm-"}

// ReservedProjectIDs are devm-internal storage directory names under
// the daemon's Application Support root. A project.name colliding
// with one of these would shadow devm's own storage layout, and purge
// never treats one as a project's directory.
var ReservedProjectIDs = map[string]bool{
	"bin": true, "state": true, "iron-proxy": true,
	"mutagen": true, "mutagen-ssh-dir": true, "ssh": true, "secrets": true,
	"ca": true, "softnet-bin": true, "volumes": true, "recipes": true,
}

// reservedMacPorts are ports mac_services may not declare — softnet
// already forwards these for DNS/HTTP/NTP/HTTPS from the guest.
var reservedMacPorts = map[int]struct{}{53: {}, 80: {}, 123: {}, 443: {}}

// dnsLabelRe matches a lowercase DNS label (RFC 1123 subset): starts
// with [a-z0-9], up to 63 chars of [a-z0-9-].
var dnsLabelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (c Config) validateMacServices() error {
	seen := map[string]struct{}{}
	for i, m := range c.MacServices {
		if m == nil {
			return fmt.Errorf("mac_services[%d]: nil entry", i)
		}
		if !dnsLabelRe.MatchString(m.Name) {
			return fmt.Errorf("mac_services[%d].name %q: must match %s", i, m.Name, dnsLabelRe.String())
		}
		if _, dup := seen[m.Name]; dup {
			return fmt.Errorf("mac_services[%d].name %q: duplicate", i, m.Name)
		}
		seen[m.Name] = struct{}{}
		if m.Port < 1 || m.Port > 65535 {
			return fmt.Errorf("mac_services[%d].port %d: out of range 1..65535", i, m.Port)
		}
		if _, bad := reservedMacPorts[m.Port]; bad {
			return fmt.Errorf("mac_services[%d].port %d: reserved by softnet", i, m.Port)
		}
	}
	return nil
}

func (c Config) validatePeerServicesShape() error {
	seen := map[string]struct{}{}
	for i, p := range c.PeerServices {
		if p == nil {
			return fmt.Errorf("peer_services[%d]: nil entry", i)
		}
		if !dnsLabelRe.MatchString(p.Project) {
			return fmt.Errorf("peer_services[%d].project %q: must match %s", i, p.Project, dnsLabelRe.String())
		}
		if _, dup := seen[p.Project]; dup {
			return fmt.Errorf("peer_services[%d].project %q: duplicate", i, p.Project)
		}
		seen[p.Project] = struct{}{}
	}
	return nil
}

// GuestHomeDir is the guest-side parent for every repo clone. Every
// repo entity's guest path is `<GuestHomeDir>/<label>` and every
// $WORKSPACE substitution in cfg.Env resolves to the primary repo's
// guest path here (not the Mac cwd — the guest does not
// mirror the Mac's absolute path).
const GuestHomeDir = "/home/devm"

// PrimaryRepoName returns the name of repos' primary entry: the one
// explicitly marked Primary, or else the sole entry with a nil URL.
// Returns "" if no entry qualifies (no repos declared, or an ambiguous
// configuration that validateRepos would reject). It is the one
// definition of "the primary repo".
func PrimaryRepoName(repos map[string]RepoConfig) string {
	var urlNilName string
	urlNilCount := 0
	for name, r := range repos {
		if r.Primary != nil && *r.Primary {
			return name
		}
		if r.URL == nil {
			urlNilName = name
			urlNilCount++
		}
	}
	if urlNilCount == 1 {
		return urlNilName
	}
	return ""
}

// SanitizeDerivedLabel strips a leading '.' from a derived-label leaf
// so common dotfile-rooted paths (e.g. /home/devm/.claude, whose leaf
// `.claude` mutagen rejects) produce a usable default. Applied only to
// derivations; explicit `label:` values are pass-through and validated
// as-is by validateLabels.
func SanitizeDerivedLabel(leaf string) string {
	return strings.TrimPrefix(leaf, ".")
}

// ResolveLabel returns the mutagen sync label for one repos.<name>
// entry: an explicit `label:` always wins; else a repo with a URL
// uses BareCloneName; else (the URL-nil primary) the basename of
// macCwd, sanitized to strip a leading dot.
func (r RepoConfig) ResolveLabel(macCwd string) string {
	if r.Label != nil {
		return *r.Label
	}
	if r.URL != nil {
		return BareCloneName(*r.URL)
	}
	return SanitizeDerivedLabel(filepath.Base(macCwd))
}

// PrimaryGuestPath returns cfg's primary repo's guest-side path
// (`/home/devm/<label>`), or "" if no repo is declared. This is the
// path that $WORKSPACE expands to in cfg.Env — under mutagen-volumes
// the guest workspace lives at a label-derived path, not the Mac
// project directory's absolute path.
func (c *Config) PrimaryGuestPath(macCwd string) string {
	name := PrimaryRepoName(c.Repos)
	if name == "" {
		return ""
	}
	return filepath.Join(GuestHomeDir, c.Repos[name].ResolveLabel(macCwd))
}

// BareCloneName derives a repo's default label from its clone URL:
// strips a trailing ".git", then keeps the path segment after the
// last "/" or ":" — "git@github.com:me/foo.git" → "foo".
func BareCloneName(url string) string {
	trimmed := strings.TrimSuffix(url, ".git")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	if i := strings.LastIndex(trimmed, ":"); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	return trimmed
}

// cwdLabelPlaceholder is the label derived for a URL-nil primary repo
// when macCwd is unknown. Production callers always resolve through
// ValidateWithRoot, which supplies the real Mac cwd; this placeholder
// only surfaces when Validate() is called directly (unit tests).
const cwdLabelPlaceholder = "__cwd__"

// validateRepos enforces primary determination across Config.Repos:
// either exactly one entry is marked `primary: true`, or exactly one
// entry omits `url:` (implying primary — its URL derives from
// `git remote get-url origin` in the Mac cwd). The resolved primary
// must not have `volume: false`.
func (c *Config) validateRepos() error {
	if len(c.Repos) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Repos))
	for name := range c.Repos {
		names = append(names, name)
	}
	sort.Strings(names)

	var explicitPrimary []string
	var urlNilKeys []string
	for _, name := range names {
		r := c.Repos[name]
		if r.Primary != nil && *r.Primary {
			explicitPrimary = append(explicitPrimary, name)
		}
		if r.URL == nil {
			urlNilKeys = append(urlNilKeys, name)
		}
	}
	if len(explicitPrimary) > 1 {
		return fmt.Errorf("repos: multiple entries with primary: true (%v) — only one allowed", explicitPrimary)
	}

	var primaryName string
	switch {
	case len(explicitPrimary) == 1:
		primaryName = explicitPrimary[0]
	case len(urlNilKeys) == 1:
		primaryName = urlNilKeys[0]
	case len(urlNilKeys) == 0:
		return fmt.Errorf("repos: no primary — either mark one entry `primary: true` or omit `url:` on one entry (URL derives from `git remote get-url origin`)")
	default:
		return fmt.Errorf("repos: multiple entries without a `url:` (%v) — mark exactly one `primary: true`", urlNilKeys)
	}

	primary := c.Repos[primaryName]
	if primary.Volume != nil && !*primary.Volume {
		return fmt.Errorf("repos.%s: primary cannot have volume: false", primaryName)
	}

	// Secondary repos must declare URL explicitly (they don't derive from
	// `git remote get-url origin`; only the primary does).
	for _, name := range names {
		if name == primaryName {
			continue
		}
		if c.Repos[name].URL == nil {
			return fmt.Errorf("repos.%s: url is required for secondary repos (only the primary derives URL from `git remote get-url origin`)", name)
		}
	}
	return nil
}

// labelOwner names one entity (a repos: or volumes: entry) that
// derived or declared a given mutagen sync label. explicit is true
// when the user set `label:` themselves — determines whether an
// invalid-label error advises editing the field or adding one.
type labelOwner struct {
	kind, name, label string
	explicit          bool
}

// validateLabels checks the flat label namespace shared by repos: and
// volumes:: (1) every label (derived or explicit) is a legal mutagen
// session-component name, and (2) no two entries resolve to the same
// label. A derived label from repos with url: → bare-clone name; the
// url-nil primary repo → basename of macCwd (or cwdLabelPlaceholder
// when macCwd is unknown); volumes → leaf-dir of path:. Derived leafs
// are run through SanitizeDerivedLabel to strip a leading dot.
func (c *Config) validateLabels(macCwd string) error {
	var owners []labelOwner

	repoNames := make([]string, 0, len(c.Repos))
	for name := range c.Repos {
		repoNames = append(repoNames, name)
	}
	sort.Strings(repoNames)
	for _, name := range repoNames {
		r := c.Repos[name]
		label := r.ResolveLabel(macCwd)
		if r.Label == nil && r.URL == nil && macCwd == "" {
			label = cwdLabelPlaceholder
		}
		owners = append(owners, labelOwner{"repos", name, label, r.Label != nil})
	}

	volNames := make([]string, 0, len(c.Volumes))
	for name := range c.Volumes {
		volNames = append(volNames, name)
	}
	sort.Strings(volNames)
	for _, name := range volNames {
		v := c.Volumes[name]
		explicit := v.Label != nil
		owners = append(owners, labelOwner{"volumes", name, v.ResolveLabel(), explicit})
	}

	// Reject any label mutagen would refuse. Derived labels that still
	// end up invalid after sanitize (e.g. `/home/devm/foo.bar` → `foo.bar`)
	// tell the user to add an explicit `label:`; explicit invalid labels
	// tell them to change the field they already wrote.
	for _, o := range owners {
		if o.label == cwdLabelPlaceholder {
			// deferred: real macCwd unknown at this validate site
			continue
		}
		if err := syncname.CheckName(o.label); err != nil {
			if o.explicit {
				return fmt.Errorf(
					"%s.%s: label %q is not a valid mutagen session name: %w",
					o.kind, o.name, o.label, err)
			}
			return fmt.Errorf(
				"%s.%s: derived label %q is not a valid mutagen session name: %w; "+
					"add an explicit `label:` to this entry",
				o.kind, o.name, o.label, err)
		}
	}

	// A mirror lives at <RuntimeDir>/<project>/<label>, beside the
	// daemon's own stores; a label naming one would sync guest files
	// into it. A label that is the config session's would share its
	// session name and session config file. The Mac's default
	// filesystem ignores case, so none of the checks below does.
	for _, o := range owners {
		if o.label == cwdLabelPlaceholder {
			continue
		}
		if projectdir.IsStore(o.label) {
			return fmt.Errorf(
				"%s.%s: label %q is reserved — devm keeps its own data under that name in the project's directory; set a different explicit `label:`",
				o.kind, o.name, o.label)
		}
		if strings.EqualFold(o.label, syncname.ConfigSyncLabel) {
			return fmt.Errorf(
				"%s.%s: label %q is reserved — devm's session syncing the project's config files uses it; set a different explicit `label:`",
				o.kind, o.name, o.label)
		}
	}

	seen := map[string]labelOwner{}
	for _, o := range owners {
		key := strings.ToLower(o.label)
		if prior, ok := seen[key]; ok {
			return fmt.Errorf(
				"label %q: %s.%s and %s.%s both resolve to it — set an explicit `label:` on one",
				o.label, prior.kind, prior.name, o.kind, o.name)
		}
		seen[key] = o
	}
	return nil
}

// ValidateWithRoot is like Validate but also resolves the label of a
// primary repo with neither `url:` nor `label:` from the project
// folder's name, so the volume and label checks cover that repo too.
// Callers that have the project folder (devm's config loader) should
// prefer ValidateWithRoot; the parameter-free Validate skips that repo.
func (c Config) ValidateWithRoot(projectRoot string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := c.validateVolumes(projectRoot); err != nil {
		return err
	}
	if err := c.validateLabels(projectRoot); err != nil {
		return err
	}
	return nil
}

func (c Config) Validate() error {
	if err := c.Project.Validate(); err != nil {
		return err
	}
	if err := c.Network.validate(); err != nil {
		return err
	}
	if c.Disk != nil {
		gib, err := ParseDiskSize(*c.Disk)
		if err != nil {
			return err
		}
		if gib < DefaultDiskSizeGB {
			return fmt.Errorf("disk: %dG is below the %dG minimum (the base image default)", gib, DefaultDiskSizeGB)
		}
	}
	if c.Memory != nil {
		if _, err := ParseMemorySize(*c.Memory); err != nil {
			return err
		}
	}
	if c.Cpu != nil {
		if *c.Cpu <= 0 {
			return fmt.Errorf("cpu: %d must be a positive integer", *c.Cpu)
		}
	}
	// Batch the sizing-field checks so a single `devm validate` run
	// surfaces every malformed override, not just the first.
	var sizingErrs []error
	if c.Swap != nil {
		if _, err := ParseSizeOrPercent(*c.Swap); err != nil {
			sizingErrs = append(sizingErrs, fmt.Errorf("swap: %w", err))
		}
	}
	if c.Docker != nil && c.Docker.BuildCache != nil {
		if _, err := ParseSizeOrPercent(*c.Docker.BuildCache); err != nil {
			sizingErrs = append(sizingErrs, fmt.Errorf("docker.buildCache: %w", err))
		}
	}
	if len(sizingErrs) > 0 {
		return errors.Join(sizingErrs...)
	}
	names := make([]string, 0, c.Services.Len())
	for name := range c.Services.Entries {
		names = append(names, name)
	}
	sort.Strings(names)
	seenHosts := make(map[string]string)
	seenPorts := make(map[int]string)
	for _, name := range names {
		svc := c.Services.Entries[name]
		for _, prefix := range ReservedServicePrefixes {
			if strings.HasPrefix(name, prefix) {
				return fmt.Errorf("services.%s: names starting with %q are reserved for devm's own units", name, prefix)
			}
		}
		if err := svc.Validate(); err != nil {
			return fmt.Errorf("services.%s: %w", name, err)
		}
		if svc.Hostname != "" {
			if prev, ok := seenHosts[svc.Hostname]; ok {
				return fmt.Errorf("duplicate hostname %q in services %s and %s", svc.Hostname, prev, name)
			}
			seenHosts[svc.Hostname] = name
		}
		if svc.Port != 0 {
			if svc.Port < 1 || svc.Port > 65535 {
				return fmt.Errorf("services.%s: port %d out of range (1-65535)", name, svc.Port)
			}
			// Port 22 is reserved for devm's guest SSH tunnel — the
			// per-project softnet ingress always exposes the guest's
			// :22 on the host at :22 (see internal/host/expose.go
			// computeExposeMap). A service that also claims :22 collides
			// with SSH in ingress.apply, which keys by HostPort and
			// last-write-wins silently.
			if svc.Port == 22 {
				return fmt.Errorf("services.%s: port 22 is reserved for devm's guest SSH tunnel", name)
			}
			if prev, ok := seenPorts[svc.Port]; ok {
				return fmt.Errorf("duplicate port %d in services %s and %s", svc.Port, prev, name)
			}
			seenPorts[svc.Port] = name
		}
	}
	if err := c.validateVolumes(""); err != nil {
		return err
	}
	if err := c.validateSecretBindings(); err != nil {
		return err
	}
	if err := c.validateRepos(); err != nil {
		return err
	}
	{
		names := make([]string, 0, len(c.Repos))
		for name := range c.Repos {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if err := c.Repos[name].validateCommands(); err != nil {
				return fmt.Errorf("repo %q: %w", name, err)
			}
		}
	}
	if err := c.validateFunctionReferences(); err != nil {
		return err
	}
	if err := c.validateSnapshots(c.Functions); err != nil {
		return err
	}
	if err := c.validateCron(); err != nil {
		return err
	}
	if err := c.validateMacServices(); err != nil {
		return err
	}
	if err := c.validatePeerServicesShape(); err != nil {
		return err
	}
	if err := c.validateSSHTargets(); err != nil {
		return err
	}
	if err := c.validateLabels(""); err != nil {
		return err
	}
	return nil
}

// validateSecretBindings checks that every secret is named on both sides
// of the config: `env:` (which delivers the opaque token into the guest)
// and `network.allow[].secrets` (which scopes the hosts iron-proxy may
// substitute it for). Either half alone is inert, and inert in a way
// that surfaces as an upstream 401 rather than as a devm error —
// requests carry the literal `__DEVM_SECRET_<name>__` token.
//
// The two halves aren't redundant: `env:` binds a secret to one or more
// environment variable names (GH_TOKEN and GITHUB_TOKEN can both carry
// one github_token), while `network.allow` binds it to hosts. Only the
// name is shared, so only the name can be cross-checked.
func (c Config) validateSecretBindings() error {
	envRefs := map[string]bool{}
	collect := func(env map[string]EnvValue) {
		for _, v := range env {
			if v.IsSecret() {
				envRefs[v.Secret.Name] = true
			}
		}
	}
	collect(c.Env)
	for _, svc := range c.Services.Entries {
		collect(svc.Env)
	}

	hosts := c.Network.SecretHosts()

	unscoped := make([]string, 0, len(envRefs))
	for name := range envRefs {
		if len(hosts[name]) == 0 {
			unscoped = append(unscoped, name)
		}
	}
	sort.Strings(unscoped)
	if len(unscoped) > 0 {
		return fmt.Errorf(
			"secret %s referenced in env but bound to no host — add it to a network.allow entry's secrets: list, or requests will carry the unsubstituted token",
			strings.Join(quoteAll(unscoped), ", "))
	}

	undelivered := make([]string, 0, len(hosts))
	for name := range hosts {
		if !envRefs[name] {
			undelivered = append(undelivered, name)
		}
	}
	sort.Strings(undelivered)
	if len(undelivered) > 0 {
		return fmt.Errorf(
			"secret %s bound to a host in network.allow but never referenced by an env value — add `SOME_VAR: !secret <name>` under env:, or it is never delivered to the guest",
			strings.Join(quoteAll(undelivered), ", "))
	}
	return nil
}

// validateFunctionReferences checks that every function name referenced
// from devm.yaml resolves against Config.Functions — the sorted,
// deduplicated union of top-level function names devm.sh and
// devm.me.sh declared (populated by config.Load). Two reference
// sites: repos.<name>.commands (each entry) and services.<name>.exec
// when its YAML source was a scalar (Service.ExecFunc). Iteration is
// sorted so the first mismatch in map order is deterministic.
func (c Config) validateFunctionReferences() error {
	funcSet := make(map[string]bool, len(c.Functions))
	for _, f := range c.Functions {
		funcSet[f] = true
	}

	repoNames := make([]string, 0, len(c.Repos))
	for name := range c.Repos {
		repoNames = append(repoNames, name)
	}
	sort.Strings(repoNames)
	for _, name := range repoNames {
		for _, fn := range c.Repos[name].Commands {
			if !funcSet[fn] {
				return fmt.Errorf(`repos.%s.commands: function %q is not defined in devm.sh (or devm.me.sh)`, name, fn)
			}
		}
	}

	svcNames := make([]string, 0, c.Services.Len())
	for name := range c.Services.Entries {
		svcNames = append(svcNames, name)
	}
	sort.Strings(svcNames)
	for _, name := range svcNames {
		fn := c.Services.Entries[name].ExecFunc
		if fn == "" {
			continue
		}
		if !funcSet[fn] {
			return fmt.Errorf(`services.%s.exec: function %q is not defined in devm.sh (or devm.me.sh)`, name, fn)
		}
	}
	return nil
}

func quoteAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strconv.Quote(n)
	}
	return out
}
