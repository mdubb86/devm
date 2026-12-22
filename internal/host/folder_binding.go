package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/snapshot"
	"github.com/mdubb86/devm/internal/volimage"
)

// Every project folder devm has seen has a record. While a project is
// set up or approved there the folder is bound to that project's name;
// teardown releases it but keeps the record, with the bytes last
// approved there.
//
// The folder's devm.yaml can be edited at any time, project.name
// included. A bound folder refuses another name, and a project bound to
// a folder is not started from another. Nothing is approved without
// `devm approve`; in a released folder it shows the diff against the
// folder's last approval.
//
// The folder is identified by its device and inode (os.Stat, which
// follows symlinks) rather than by the path string. Elsewhere devm uses
// the Mac cwd literally; that is enough to find files, but a record
// keyed by spelling would let a symlink to the folder, or another case
// of its name on a case-insensitive volume, pass as an unseen folder.

// folderRefusal is a refusal the user resolves: a folder devm will not
// use for the project named. The host answers it FailedPrecondition with
// its message.
type folderRefusal interface {
	error
	folderRefusal()
}

// FolderBoundError means a folder and a project name do not go together:
// the folder is bound to project Bound while the request named
// Requested, or the project is bound to another folder, Elsewhere.
type FolderBoundError struct {
	Folder    string
	Bound     string
	Requested string
	Elsewhere string
}

func (e *FolderBoundError) Error() string {
	if e.Elsewhere != "" {
		return fmt.Sprintf("project %s belongs to the folder %s; run devm there, not in %s", e.Requested, e.Elsewhere, e.Folder)
	}
	return fmt.Sprintf("this folder (%s) belongs to project %s; devm.yaml now says %s. "+
		"To rename the project, set project.name back to %s and run `devm teardown`, then change the name, run `devm approve`, and run `devm start`.",
		e.Folder, e.Bound, e.Requested, e.Bound)
}

func (*FolderBoundError) folderRefusal() {}

// FolderImagesError means project Requested's repo and volume images
// belong to another folder, Owner: a project of that name was set up
// there and torn down, and its images kept. A folder elsewhere that took
// the name would mount another project's data.
type FolderImagesError struct {
	Folder    string
	Requested string
	Owner     string
}

func (e *FolderImagesError) Error() string {
	free := "To free the name, delete them: `devm purge` once that project is torn down, or `devm volume rm <name>` for each one, run in that folder once its devm.yaml no longer declares it."
	if filepath.Clean(e.Owner) == filepath.Clean(e.Folder) {
		return fmt.Sprintf("project %s's repos and volumes belong to the folder devm recorded at %s, and that folder is still there as it was; devm cannot tell this one from it. %s",
			e.Requested, e.Owner, free)
	}
	return fmt.Sprintf("project %s's repos and volumes belong to the folder %s; run devm there, not in %s. "+
		"A folder that replaces it at that same path (a re-clone, a restore, a new Mac) takes them over. %s",
		e.Requested, e.Owner, e.Folder, free)
}

func (*FolderImagesError) folderRefusal() {}

// FolderReleasedError means a folder teardown released last held
// project Last, and devm.yaml now names Requested, which is not approved
// there yet.
type FolderReleasedError struct {
	Folder    string
	Last      string
	Requested string
}

func (e *FolderReleasedError) Error() string {
	return fmt.Sprintf("this folder (%s) last held project %s; devm.yaml now says %s. Run `devm approve` to approve the new name.", e.Folder, e.Last, e.Requested)
}

func (*FolderReleasedError) folderRefusal() {}

// FolderRefusedError means the folder is inside devm's own data
// directory, which holds devm's state and the projects' volume images,
// and which teardown and purge delete from.
type FolderRefusedError struct {
	Folder     string
	RuntimeDir string
}

func (e *FolderRefusedError) Error() string {
	return fmt.Sprintf("this folder (%s) is inside devm's own data directory (%s), which holds devm's state and volume images; run devm from your project's own folder", e.Folder, e.RuntimeDir)
}

func (*FolderRefusedError) folderRefusal() {}

// FolderClaimedTwiceError means two projects' baselines record the
// folder, and devm will not guess which it belongs to.
type FolderClaimedTwiceError struct {
	Folder   string
	Projects []string
}

func (e *FolderClaimedTwiceError) Error() string {
	return fmt.Sprintf("projects %s all record this folder (%s) as theirs; run `devm teardown` for the ones that no longer live here", strings.Join(e.Projects, ", "), e.Folder)
}

func (*FolderClaimedTwiceError) folderRefusal() {}

// approvedFiles is the bytes of the four config files as last approved.
type approvedFiles struct {
	DevmYAML []byte  `json:"devm_yaml"`
	MeYAML   []byte  `json:"me_yaml,omitempty"`
	DevmSH   []byte  `json:"devm_sh,omitempty"`
	DevmMeSH []byte  `json:"devm_me_sh,omitempty"`
	Origin   *string `json:"origin,omitempty"`
}

// folderRecord is one seen folder's record.
type folderRecord struct {
	Project string `json:"project"`
	MacCwd  string `json:"mac_cwd"`
	// Released is set by teardown: no project is set up in the folder,
	// and Approved holds the bytes last approved there.
	Released bool           `json:"released,omitempty"`
	Approved *approvedFiles `json:"approved,omitempty"`
}

// SkipReporter receives what the folder check passed over instead of
// failing on: another project's baseline it could not read. The daemon
// reports it with daemonlog.Errorf (DaemonFolderSkip).
type SkipReporter func(error)

// DaemonFolderSkip is the SkipReporter for code running in the daemon.
func DaemonFolderSkip(err error) {
	daemonlog.Errorf(context.Background(), "folder record: %v (continuing)", err)
}

// FolderRecordsDir holds one record per folder devm has seen.
func FolderRecordsDir(cfg identity.Config) string {
	return filepath.Join(StateDir(cfg), "folders")
}

// lockFolderRecords takes the folder records' lock. It is an flock
// because the records are written from two processes: the daemon
// (start, reconcile, approve, adopt, and each command's folder check)
// and the CLI (teardown's release). The project lock does not cover them either: two
// starts of one folder under different names hold different ones.
func lockFolderRecords(cfg identity.Config) (unlock func(), err error) {
	dir := FolderRecordsDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir folder records: %w", err)
	}
	return snapshot.Lock(dir)
}

// folderKey names macCwd's record by the folder's identity on disk.
func folderKey(macCwd string) (string, error) {
	fi, err := os.Stat(macCwd)
	if err != nil {
		return "", fmt.Errorf("identify folder %s: %w", macCwd, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("identify folder %s: no device and inode on this platform", macCwd)
	}
	return fmt.Sprintf("%d-%d", st.Dev, st.Ino), nil
}

// insideRuntimeDir reports whether macCwd is cfg's runtime directory or
// inside it, comparing the folders themselves (os.SameFile) up the
// symlink-resolved path, never path strings.
func insideRuntimeDir(cfg identity.Config, macCwd string) (bool, error) {
	runtime, err := os.Stat(cfg.RuntimeDir())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat runtime dir: %w", err)
	}
	dir, err := filepath.EvalSymlinks(macCwd)
	if err != nil {
		return false, fmt.Errorf("resolve folder %s: %w", macCwd, err)
	}
	for {
		fi, err := os.Stat(dir)
		if err != nil {
			return false, fmt.Errorf("stat %s: %w", dir, err)
		}
		if os.SameFile(fi, runtime) {
			return true, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}

func readFolderRecord(cfg identity.Config, key string) (*folderRecord, error) {
	body, err := os.ReadFile(filepath.Join(FolderRecordsDir(cfg), key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read folder record %s: %w", key, err)
	}
	var r folderRecord
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parse folder record %s: %w", key, err)
	}
	return &r, nil
}

func writeFolderRecord(cfg identity.Config, key string, r folderRecord) error {
	dir := FolderRecordsDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir folder records: %w", err)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, key+".json.*")
	if err != nil {
		return fmt.Errorf("create folder record: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write folder record: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, key+".json")); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename folder record: %w", err)
	}
	return nil
}

// eachFolderRecord calls fn for every record. Caller holds
// lockFolderRecords.
func eachFolderRecord(cfg identity.Config, fn func(key string, r folderRecord) error) error {
	entries, err := os.ReadDir(FolderRecordsDir(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list folder records: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".json")
		r, err := readFolderRecord(cfg, key)
		if err != nil {
			return err
		}
		if err := fn(key, *r); err != nil {
			return err
		}
	}
	return nil
}

// baselineOwner returns the project whose provisioned baseline records
// the folder key, for a folder with no record yet (one started before
// folders had records), or "" if none does. A baseline that cannot be
// read or parsed is another project's problem: it is skipped and
// reported to skipped. A baseline whose folder is gone is not this
// folder; one whose folder cannot be checked fails the lookup. Two
// baselines recording the folder refuse with *FolderClaimedTwiceError.
func baselineOwner(cfg identity.Config, key, macCwd string, skipped SkipReporter) (string, error) {
	entries, err := os.ReadDir(StateDir(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("list baselines: %w", err)
	}
	var owners []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		project := strings.TrimSuffix(e.Name(), ".json")
		body, err := os.ReadFile(filepath.Join(StateDir(cfg), e.Name()))
		if err != nil {
			skipped(fmt.Errorf("skipped the unreadable baseline of %s: %w", project, err))
			continue
		}
		var snap StateSnapshot
		if err := json.Unmarshal(body, &snap); err != nil {
			skipped(fmt.Errorf("skipped the unparseable baseline of %s: %w", project, err))
			continue
		}
		if snap.MacCwd == "" {
			continue
		}
		other, err := folderKey(snap.MacCwd)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("check the folder of %s: %w", project, err)
		}
		if other == key {
			owners = append(owners, project)
		}
	}
	switch len(owners) {
	case 0:
		return "", nil
	case 1:
		return owners[0], nil
	}
	sort.Strings(owners)
	return "", &FolderClaimedTwiceError{Folder: macCwd, Projects: owners}
}

// folderState is what devm knows of a folder: its record (nil if none),
// and the project it belongs to now ("" if none).
type folderState struct {
	key    string
	record *folderRecord
	owner  string
	// real is the folder's real path (realFolderPath), what records hold.
	real string
}

// checkFolder refuses project in macCwd with a folderRefusal when the
// folder is inside the runtime dir, belongs to another project, or the
// project belongs to another folder that still exists, or has repo and
// volume images another folder made. A folder with no
// record that a baseline records gets its record here, bound to that
// baseline's project, so the folder stays seen once the baseline is
// gone (teardown removes it). Caller holds lockFolderRecords.
func checkFolder(cfg identity.Config, project, macCwd string, skipped SkipReporter) (folderState, error) {
	inside, err := insideRuntimeDir(cfg, macCwd)
	if err != nil {
		return folderState{}, err
	}
	if inside {
		return folderState{}, &FolderRefusedError{Folder: macCwd, RuntimeDir: cfg.RuntimeDir()}
	}
	key, err := folderKey(macCwd)
	if err != nil {
		return folderState{}, err
	}
	real, err := realFolderPath(macCwd)
	if err != nil {
		return folderState{}, err
	}
	record, err := readFolderRecord(cfg, key)
	if err != nil {
		return folderState{}, err
	}
	st := folderState{key: key, record: record, real: real}
	switch {
	case record != nil && !record.Released:
		st.owner = record.Project
	case record == nil:
		if st.owner, err = baselineOwner(cfg, key, macCwd, skipped); err != nil {
			return folderState{}, err
		}
		if st.owner != "" {
			adopted := folderRecord{Project: st.owner, MacCwd: real}
			if err := writeFolderRecord(cfg, key, adopted); err != nil {
				return folderState{}, err
			}
			st.record = &adopted
		}
	}
	if st.owner != "" && st.owner != project {
		return folderState{}, &FolderBoundError{Folder: macCwd, Bound: st.owner, Requested: project}
	}
	err = eachFolderRecord(cfg, func(otherKey string, r folderRecord) error {
		if otherKey == key || r.Released || r.Project != project {
			return nil
		}
		// The binding holds only while its folder still exists as that
		// folder (not deleted, not replaced by another at the path).
		live, err := folderKey(r.MacCwd)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check the folder %s is bound to: %w", project, err)
		}
		if live != otherKey {
			return nil
		}
		return &FolderBoundError{Folder: macCwd, Requested: project, Elsewhere: r.MacCwd}
	})
	if err != nil {
		return folderState{}, err
	}
	// Images outlive teardown, which releases the folder: they still
	// belong to the folder that made them, or to one that replaced it at
	// its path. The start's claim (ensureVolumeDisks) answers by the same
	// rule, so neither refuses what the other lets through.
	err = volimage.CheckClaim(cfg, project, volimage.Folder{Key: key, Path: real}, folderGone)
	if imagesErr := folderImagesError(project, macCwd, err); imagesErr != nil {
		return folderState{}, imagesErr
	}
	if err != nil {
		return folderState{}, err
	}
	return st, nil
}

// realFolderPath is the folder macCwd names as it really is: symlinks
// resolved, and each component spelled as its directory lists it (the
// Mac's default filesystem ignores case, so another case names the same
// folder). Folder records and the image claim hold this path, so a
// symlink retargeted later, or another spelling, names no other folder.
func realFolderPath(macCwd string) (string, error) {
	resolved, err := filepath.EvalSymlinks(macCwd)
	if err != nil {
		return "", fmt.Errorf("resolve folder %s: %w", macCwd, err)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve folder %s: %w", macCwd, err)
	}
	real := string(filepath.Separator)
	for _, c := range strings.Split(strings.TrimPrefix(resolved, real), string(filepath.Separator)) {
		if c == "" {
			continue
		}
		entries, err := os.ReadDir(real)
		if err != nil {
			return "", fmt.Errorf("resolve folder %s: %w", macCwd, err)
		}
		name, folded := "", []string(nil)
		for _, e := range entries {
			switch {
			case e.Name() == c:
				name = c
			case strings.EqualFold(e.Name(), c):
				folded = append(folded, e.Name())
			}
		}
		if name == "" {
			if len(folded) != 1 {
				return "", fmt.Errorf("resolve folder %s: %s lists %d entries named %q in any case", macCwd, real, len(folded), c)
			}
			name = folded[0]
		}
		real = filepath.Join(real, name)
	}
	return real, nil
}

// folderGone reports whether folder f is no longer at its recorded path
// as itself: the path is gone, or another folder is there now.
func folderGone(f volimage.Folder) (bool, error) {
	key, err := folderKey(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return key != f.Key, nil
}

// folderImagesError is err as the user sees it when it is the image
// store's refusal of a folder, nil otherwise.
func folderImagesError(project, macCwd string, err error) error {
	var owned *volimage.FolderError
	if !errors.As(err, &owned) {
		return nil
	}
	return &FolderImagesError{Folder: macCwd, Requested: project, Owner: owned.Owner.Path}
}

// CheckFolderBinding refuses project in macCwd with a folderRefusal
// (see checkFolder). A folder devm has not seen passes.
func CheckFolderBinding(cfg identity.Config, project, macCwd string, skipped SkipReporter) error {
	unlock, err := lockFolderRecords(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = checkFolder(cfg, project, macCwd, skipped)
	return err
}

// folderProject is the project a command run in macCwd acts on. named
// is project.name from the working copy, which the guest can rewrite;
// it stands only when it is the name the folder's record holds, bound
// or released by teardown, and otherwise the command is refused with a
// folderRefusal. A folder with no record has never had a VM started in
// it (a start binds the folder first), so no guest has written its
// devm.yaml, and named stands.
func folderProject(cfg identity.Config, named, macCwd string, skipped SkipReporter) (string, error) {
	unlock, err := lockFolderRecords(cfg)
	if err != nil {
		return "", err
	}
	defer unlock()
	st, err := checkFolder(cfg, named, macCwd, skipped)
	if err != nil {
		return "", err
	}
	if st.record != nil && st.record.Project != named {
		return "", &FolderReleasedError{Folder: macCwd, Last: st.record.Project, Requested: named}
	}
	return named, nil
}

// BindFolder binds macCwd to project, refusing with a folderRefusal
// as CheckFolderBinding does. `devm approve` binds a folder to the name
// it approves; a start or reconcile binds it once its config passed
// approval, which is how a folder teardown released is bound again.
func BindFolder(cfg identity.Config, project, macCwd string, skipped SkipReporter) error {
	unlock, err := lockFolderRecords(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := checkFolder(cfg, project, macCwd, skipped)
	if err != nil {
		return err
	}
	if st.record != nil && !st.record.Released && st.record.Project == project {
		return nil
	}
	return writeFolderRecord(cfg, st.key, folderRecord{Project: project, MacCwd: st.real})
}

// ReleaseProjectFolders releases every folder bound to project, keeping
// in each record the bytes last approved for project, so the folder can
// be set up under a new name once that is approved. Teardown calls it.
func ReleaseProjectFolders(cfg identity.Config, project string) error {
	unlock, err := lockFolderRecords(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	snap, hasSnap, err := approve.NewStore(cfg).Read(project)
	if err != nil {
		return fmt.Errorf("read approval of %s: %w", project, err)
	}
	return eachFolderRecord(cfg, func(key string, r folderRecord) error {
		if r.Released || r.Project != project {
			return nil
		}
		r.Released = true
		r.Approved = nil
		if hasSnap {
			r.Approved = &approvedFiles{DevmYAML: snap.DevmYAML, MeYAML: snap.MeYAML, DevmSH: snap.DevmSH, DevmMeSH: snap.DevmMeSH, Origin: snap.Origin}
		}
		return writeFolderRecord(cfg, key, r)
	})
}

// FolderLastApproval returns the bytes last approved in macCwd before
// its project was torn down, for `devm approve` to diff a new name
// against. ok is false when the folder has no such record.
func FolderLastApproval(cfg identity.Config, macCwd string) (last approve.Snapshot, ok bool, err error) {
	unlock, err := lockFolderRecords(cfg)
	if err != nil {
		return approve.Snapshot{}, false, err
	}
	defer unlock()
	key, err := folderKey(macCwd)
	if err != nil {
		return approve.Snapshot{}, false, err
	}
	r, err := readFolderRecord(cfg, key)
	if err != nil || r == nil || !r.Released || r.Approved == nil {
		return approve.Snapshot{}, false, err
	}
	return approve.Snapshot{DevmYAML: r.Approved.DevmYAML, MeYAML: r.Approved.MeYAML, DevmSH: r.Approved.DevmSH, DevmMeSH: r.Approved.DevmMeSH, Origin: r.Approved.Origin}, true, nil
}
