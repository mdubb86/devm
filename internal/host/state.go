package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/schema"
)

// StateDir returns the directory where per-project last-applied cfg
// snapshots live. Sibling to the socket path; same lifecycle (created
// on daemon startup, wiped on uninstall).
func StateDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "state")
}

// StateSnapshot is what the daemon persists per project. Wraps
// schema.Config with computed sidecar state (like rendered template
// installer content) that ComputeAllChanges needs but that isn't
// derivable from schema.Config alone at reconcile time (source files
// on disk may have changed since last apply).
//
// SecretHashes is the sha256(value) map for every `!secret NAME` ref
// this snapshot was written with. Comparing against the values freshly
// resolved from the secret store is how the diff engine detects a
// rotated secret — the ref syntax hasn't changed but the stored value
// has. Values themselves never persist in the snapshot.
type StateSnapshot struct {
	Cfg              schema.Config     `json:"cfg"`
	TemplateContents map[string]string `json:"template_contents,omitempty"` // basename -> rendered installer content
	SecretHashes     map[string]string `json:"secret_hashes,omitempty"`     // secret name -> hex sha256(resolved value)

	// ProxyVersion is ironproxy.EmbeddedSha256() as of the last time this
	// project's iron-proxy was spawned. A running proxy whose stamp differs
	// from the current EmbeddedSha256() is STALE (spawned by an older devm
	// build) and should be respawned on the current binary.
	ProxyVersion string `json:"proxy_version,omitempty"`

	// BundleFingerprint is the daemon Build.Fingerprint recorded
	// the last time a provisioning bundle was piped into this
	// project's guest. Compared against the running daemon's
	// Fingerprint by reconcile drift detection and by the daemon-
	// startup catchup sweep to decide whether the guest is running
	// stale devm / env-template bytes.
	BundleFingerprint string `json:"bundle_fingerprint,omitempty"`

	// MacCwd is the project's Mac-side working directory, recorded here
	// by every start and every reconcile, for the
	// daemon-only paths that need the folder with no request to hand
	// (the cache rehydrate, the folder binding, a bundle refresh).
	MacCwd string `json:"mac_cwd,omitempty"`

	// ExpectedSessionLabels is the project's complete mutagen sync-
	// session label set, as volumeSync or a live reconcile last set
	// the sessions up, rehydrated into cache.ProjectRow on
	// daemon-restart adopt. Without this an
	// adopted-running project's missing-session detection is deferred
	// until the next `devm start` — the monitor otherwise has no way to
	// know which labels it should be seeing. Order matches BuildEntities
	// (config-sync label first, then every !NoMirror entity).
	ExpectedSessionLabels []string `json:"expected_session_labels,omitempty"`
}

// ReadStateSnapshot loads the persisted snapshot (the baseline) for a
// project. Returns (nil, nil) only when the file is absent: the project
// never finished provisioning.
//
// A baseline that exists but cannot be read or parsed is an error that
// names the file, and the file is left where it is. Treating it as
// absent would make the next start recreate the VM, deleting its disk.
func ReadStateSnapshot(cfg identity.Config, projectID string) (*StateSnapshot, error) {
	if err := projectname.ValidID(projectID); err != nil {
		return nil, err
	}
	path := filepath.Join(StateDir(cfg), projectID+".json")
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read baseline %s: %w", path, err)
	}
	var snap StateSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return nil, fmt.Errorf("baseline %s does not parse: %w", path, err)
	}
	return &snap, nil
}

// WriteStateSnapshot persists snap as the last-applied snapshot for
// projectID. Atomic via temp file + rename to survive daemon crashes
// mid-write.
func WriteStateSnapshot(cfg identity.Config, projectID string, snap StateSnapshot) error {
	if err := projectname.ValidID(projectID); err != nil {
		return err
	}
	if err := os.MkdirAll(StateDir(cfg), 0o700); err != nil {
		return fmt.Errorf("mkdir state dir: %w", err)
	}
	body, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	path := filepath.Join(StateDir(cfg), projectID+".json")
	tmp, err := os.CreateTemp(StateDir(cfg), projectID+".json.*")
	if err != nil {
		return fmt.Errorf("create tmp state file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write tmp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

// RemoveStateCfg deletes the snapshot for projectID, and any config-
// being-applied record with it. Idempotent — remove-of-missing is not
// an error.
func RemoveStateCfg(cfg identity.Config, projectID string) error {
	if err := projectname.ValidID(projectID); err != nil {
		return err
	}
	path := filepath.Join(StateDir(cfg), projectID+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return ClearApplyingConfig(cfg, projectID)
}

// applyingDir holds the config-being-applied records, one per project
// that has a start in flight. A subdirectory, so the state-dir listers
// (which take only *.json files) never mistake one for a baseline.
func applyingDir(cfg identity.Config) string {
	return filepath.Join(StateDir(cfg), "applying")
}

// WriteApplyingConfig records c as the config a start is applying to
// projectID's sandbox right now. It is not the provisioned baseline
// (StateSnapshot.Cfg): every package, template, bundle, proxy and
// secret diff, and what status and reconcile report as applied,
// compare against the baseline, which a start promotes only once
// provisioning succeeds. This record exists so guest requests made
// during provisioning — an install() hook's `devm snapshot restore`,
// the guest gates — see the config being provisioned. The start clears
// it when it succeeds or fails.
func WriteApplyingConfig(cfg identity.Config, projectID string, c schema.Config) error {
	if err := projectname.ValidID(projectID); err != nil {
		return err
	}
	dir := applyingDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir applying dir: %w", err)
	}
	body, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config being applied: %w", err)
	}
	tmp, err := os.CreateTemp(dir, projectID+".json.*")
	if err != nil {
		return fmt.Errorf("create tmp applying file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write tmp applying file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, projectID+".json")); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename applying file: %w", err)
	}
	return nil
}

// ReadApplyingConfig returns the config being applied to projectID, or
// (nil, nil) when no start is in flight.
func ReadApplyingConfig(cfg identity.Config, projectID string) (*schema.Config, error) {
	if err := projectname.ValidID(projectID); err != nil {
		return nil, err
	}
	path := filepath.Join(applyingDir(cfg), projectID+".json")
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config being applied %s: %w", path, err)
	}
	var c schema.Config
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, fmt.Errorf("parse config being applied %s: %w", path, err)
	}
	return &c, nil
}

// ClearApplyingConfig removes projectID's config-being-applied record.
// Clearing a missing record is not an error.
func ClearApplyingConfig(cfg identity.Config, projectID string) error {
	if err := projectname.ValidID(projectID); err != nil {
		return err
	}
	path := filepath.Join(applyingDir(cfg), projectID+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// GuestFacingConfig returns the config guest requests are checked
// against: the config being applied while a start is provisioning,
// otherwise the provisioned baseline. It returns (nil, nil) when
// neither exists: the project was never started on this daemon.
func GuestFacingConfig(cfg identity.Config, projectID string) (*schema.Config, error) {
	applying, err := ReadApplyingConfig(cfg, projectID)
	if err != nil || applying != nil {
		return applying, err
	}
	snap, err := ReadStateSnapshot(cfg, projectID)
	if err != nil || snap == nil {
		return nil, err
	}
	return &snap.Cfg, nil
}
