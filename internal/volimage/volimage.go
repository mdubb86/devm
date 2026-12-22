// Package volimage is the host's store of volume images: one sparse
// raw file per declared repo and volume, <name>.img, under
// <RuntimeDir>/<project>/volumes/, with each one's filesystem UUID and
// whether the guest finished setting it up, and the Mac folder the
// images belong to, recorded in index.json, and
// the disks the project's VM was last started with in boot.json. It is
// the only code that writes any of them.
//
// An index entry is written before its image is created and removed
// after its image is deleted, so a crash between the two leaves an
// entry without an image, a pending entry: Ensure of that name finishes
// the create (keeping the recorded UUID), Remove of it finishes the
// removal, and List and Get leave it out. An image without an entry
// fails closed.
package volimage

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
	"github.com/mdubb86/devm/internal/schema"
)

const (
	indexFile = "index.json"
	bootFile  = "boot.json"
	imageExt  = ".img"
	gib       = int64(1) << 30
)

// uuidRE matches the form index.json records: a lowercase version-4
// UUID.
var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Image is one volume image on disk.
type Image struct {
	Name           string
	Path           string
	UUID           string
	CapBytes       int64 // file length
	AllocatedBytes int64 // st_blocks*512
	// Ready is whether the guest finished setting the image up (format
	// and first fill), so a blank filesystem on it is damage, not new.
	Ready bool
}

// Store is one project's volume images.
type Store struct {
	dir          string
	addExclusion func(dir string) error
}

// ShrinkError is Ensure's refusal to make an image smaller than it is.
type ShrinkError struct {
	Name       string
	Have, Want int64
}

func (e *ShrinkError) Error() string {
	return fmt.Sprintf("volume %s: size %dG is below the image's %dG; volumes can't shrink", e.Name, e.Want/gib, e.Have/gib)
}

// BootDisk is one disk the project's VM was started with: the image
// attached at that position, as it was when the VM started.
type BootDisk struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	UUID     string `json:"uuid"`
	CapBytes int64  `json:"cap_bytes"`
}

type bootRecord struct {
	Disks []BootDisk `json:"disks"`
}

// Folder is the Mac folder a project's images belong to: Key is its
// identity on disk, the one devm's folder records use, and Path where
// it was when it claimed them.
type Folder struct {
	Key  string `json:"key"`
	Path string `json:"path"`
}

// FolderError is ClaimFolder's refusal of Claimant: the images belong
// to Owner.
type FolderError struct {
	Owner, Claimant Folder
}

func (e *FolderError) Error() string {
	return fmt.Sprintf("the project's repos and volumes belong to the folder %s", e.Owner.Path)
}

type index struct {
	// Folder is set while the store holds any entry: a store whose last
	// entry is removed belongs to no folder.
	Folder *Folder          `json:"folder,omitempty"`
	Images map[string]entry `json:"images"`
}

type entry struct {
	UUID  string `json:"uuid"`
	Ready bool   `json:"ready,omitempty"`
}

// Open opens the project's image store, creating its directory (mode
// 0700) and excluding it from Time Machine when it does not exist yet.
func Open(ident identity.Config, projectID string) (*Store, error) {
	return open(ident, projectID, tmutilAddExclusion)
}

// OpenExisting opens the project's image store for reading and
// removing, and reports false when it has none yet: unlike Open, it
// creates nothing.
func OpenExisting(ident identity.Config, projectID string) (*Store, bool, error) {
	dir := storeDir(ident, projectID)
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("volume images: stat %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return nil, false, fmt.Errorf("volume images: %s is not a directory", dir)
	}
	return &Store{dir: dir, addExclusion: tmutilAddExclusion}, true, nil
}

func storeDir(ident identity.Config, projectID string) string {
	return filepath.Join(ident.RuntimeDir(), projectID, projectdir.Volumes)
}

func open(ident identity.Config, projectID string, addExclusion func(dir string) error) (*Store, error) {
	dir := storeDir(ident, projectID)
	projectDir := filepath.Dir(dir)
	s := &Store{dir: dir, addExclusion: addExclusion}
	fi, err := os.Stat(dir)
	if err == nil {
		if !fi.IsDir() {
			return nil, fmt.Errorf("volume images: %s is not a directory", dir)
		}
		return s, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("volume images: stat %s: %w", dir, err)
	}
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		return nil, fmt.Errorf("volume images: create %s: %w", projectDir, err)
	}
	// The directory is excluded under a temporary name and renamed into
	// place, so it never exists without its exclusion: an Open that
	// finds it skips the exclusion.
	tmp, err := os.MkdirTemp(projectDir, "."+projectdir.Volumes+"-*")
	if err != nil {
		return nil, fmt.Errorf("volume images: create %s: %w", dir, err)
	}
	err = addExclusion(tmp)
	if err != nil {
		err = fmt.Errorf("exclude %s from Time Machine: %w", tmp, err)
	} else if err = os.Rename(tmp, dir); err != nil {
		err = fmt.Errorf("rename %s to %s: %w", tmp, dir, err)
	}
	if err != nil {
		if rmErr := os.Remove(tmp); rmErr != nil {
			return nil, fmt.Errorf("volume images: %w (and remove %s: %v)", err, tmp, rmErr)
		}
		return nil, fmt.Errorf("volume images: %w", err)
	}
	return s, nil
}

// tmutilAddExclusion excludes dir from Time Machine. The exclusion is
// an attribute of the directory itself: it is sticky and moves with a
// rename.
func tmutilAddExclusion(dir string) error {
	out, err := exec.Command("/usr/bin/tmutil", "addexclusion", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmutil addexclusion %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// OwnerGone reports whether folder owner is no longer at its recorded
// path as itself: the path is gone, or another folder (another device
// and inode) is there now. The caller supplies it; devm's folder
// records name folders the same way.
type OwnerGone func(owner Folder) (bool, error)

// ClaimFolder records f as the folder the store's images belong to, by
// the rule claimAllowed. The same folder at a new path records the
// path; a folder at the owner's path that replaced it (a re-clone, a
// restore, a new Mac) takes the images over, and the claim returns the
// folder it took them from. Otherwise a store another folder owns is a
// *FolderError and is left as it is. A store holding images that record
// no folder is refused: devm cannot tell whose they are.
func (s *Store) ClaimFolder(f Folder, ownerGone OwnerGone) (takenFrom *Folder, err error) {
	if f.Key == "" || f.Path == "" {
		return nil, fmt.Errorf("volume images: claim a folder with no key or path (%+v)", f)
	}
	idx, _, err := s.load()
	if err != nil {
		return nil, err
	}
	if len(idx.Images) > 0 && idx.Folder == nil {
		return nil, fmt.Errorf("volume images: %s records no folder its images belong to, so devm cannot tell whose they are; "+
			"run `devm teardown` and `devm purge` for this project to delete them, then start again", filepath.Join(s.dir, indexFile))
	}
	owner := idx.owner()
	takeover, err := claimAllowed(owner, f, ownerGone)
	if err != nil {
		return nil, err
	}
	if idx.Folder != nil && *idx.Folder == f {
		return nil, nil
	}
	idx.Folder = &f
	if err := s.write(idx); err != nil {
		return nil, err
	}
	if takeover {
		return owner, nil
	}
	return nil, nil
}

// CheckClaim answers, writing nothing, whether folder f may claim
// project's images: nil, or the refusal ClaimFolder would give.
func CheckClaim(ident identity.Config, projectID string, f Folder, ownerGone OwnerGone) error {
	s, ok, err := OpenExisting(ident, projectID)
	if err != nil || !ok {
		return err
	}
	idx, _, err := s.load()
	if err != nil {
		return err
	}
	_, err = claimAllowed(idx.owner(), f, ownerGone)
	return err
}

// claimAllowed is the one rule for whether folder f may hold images
// owner owns (nil: no one does), and whether that is a takeover. The
// same folder (same key) may, at any path. A folder at another path may
// not. A folder at the owner's path may when the owner is gone from it
// (ownerGone): it is the project's folder re-made there. While the owner
// is still there it may not; that cannot happen, as two folders cannot
// share a path, but the rule does not assume it.
func claimAllowed(owner *Folder, f Folder, ownerGone OwnerGone) (takeover bool, err error) {
	if owner == nil || owner.Key == f.Key {
		return false, nil
	}
	if filepath.Clean(owner.Path) != filepath.Clean(f.Path) {
		return false, &FolderError{Owner: *owner, Claimant: f}
	}
	gone, err := ownerGone(*owner)
	if err != nil {
		return false, fmt.Errorf("volume images: check whether the folder %s is still there: %w", owner.Path, err)
	}
	if !gone {
		return false, &FolderError{Owner: *owner, Claimant: f}
	}
	return true, nil
}

// owner is the folder the store's images belong to: the recorded
// folder while the index holds any entry, nil otherwise. A claim
// written before the first image (whose create then failed) holds
// nothing, so it binds no folder.
func (idx index) owner() *Folder {
	if len(idx.Images) == 0 {
		return nil
	}
	return idx.Folder
}

// Ensure makes name's image capBytes long: it creates a sparse image
// with a new UUID when there is none, and grows a smaller one. A larger
// image is a *ShrinkError and is left as it is.
func (s *Store) Ensure(name string, capBytes int64) (Image, error) {
	if err := checkName(name); err != nil {
		return Image{}, err
	}
	if capBytes <= 0 || capBytes%gib != 0 {
		return Image{}, fmt.Errorf("volume %s: size %d bytes is not a positive whole number of GiB", name, capBytes)
	}
	idx, onDisk, err := s.load()
	if err != nil {
		return Image{}, err
	}
	e, recorded := idx.Images[name]
	if recorded && onDisk[name] {
		img, err := s.stat(name, e)
		if err != nil {
			return Image{}, err
		}
		if capBytes < img.CapBytes {
			return Image{}, &ShrinkError{Name: name, Have: img.CapBytes, Want: capBytes}
		}
		if capBytes == img.CapBytes {
			return img, nil
		}
		path := s.imagePath(name)
		if err := os.Truncate(path, capBytes); err != nil {
			return Image{}, fmt.Errorf("volume %s: grow %s: %w", name, path, err)
		}
		return s.stat(name, e)
	}
	// The image about to be created is blank, so its entry is not ready
	// whatever it said: an entry left by a crash mid-removal can say so.
	if !recorded || e.Ready {
		if !recorded {
			uuid, err := newUUID()
			if err != nil {
				return Image{}, err
			}
			e = entry{UUID: uuid}
		}
		e.Ready = false
		idx.Images[name] = e
		if err := s.write(idx); err != nil {
			return Image{}, err
		}
	}
	if err := s.create(name, capBytes); err != nil {
		return Image{}, err
	}
	return s.stat(name, e)
}

// create makes name's sparse image file. On failure it leaves no file,
// so the index entry stays a pending create the next Ensure finishes.
func (s *Store) create(name string, capBytes int64) error {
	path := s.imagePath(name)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("volume %s: create %s: %w", name, path, err)
	}
	err = f.Truncate(capBytes)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		if rmErr := os.Remove(path); rmErr != nil {
			return fmt.Errorf("volume %s: create %s: %w (and remove it: %v)", name, path, err, rmErr)
		}
		return fmt.Errorf("volume %s: create %s: %w", name, path, err)
	}
	return nil
}

// Get returns name's image, and false when it has none: no entry, or a
// pending one.
func (s *Store) Get(name string) (Image, bool, error) {
	if err := checkName(name); err != nil {
		return Image{}, false, err
	}
	idx, onDisk, err := s.load()
	if err != nil {
		return Image{}, false, err
	}
	e, recorded := idx.Images[name]
	if !recorded || !onDisk[name] {
		return Image{}, false, nil
	}
	img, err := s.stat(name, e)
	if err != nil {
		return Image{}, false, err
	}
	return img, true, nil
}

// List returns every image, sorted by name. A pending entry has no
// image, so it is left out.
func (s *Store) List() ([]Image, error) {
	idx, onDisk, err := s.load()
	if err != nil {
		return nil, err
	}
	names := idx.names()
	imgs := make([]Image, 0, len(names))
	for _, n := range names {
		if !onDisk[n] {
			continue
		}
		img, err := s.stat(n, idx.Images[n])
		if err != nil {
			return nil, err
		}
		imgs = append(imgs, img)
	}
	return imgs, nil
}

// Remove deletes name's image, then its index entry. An unknown name is
// an error wrapping fs.ErrNotExist.
func (s *Store) Remove(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	idx, onDisk, err := s.load()
	if err != nil {
		return err
	}
	if err := s.requireEntry(idx, name); err != nil {
		return err
	}
	if onDisk[name] {
		path := s.imagePath(name)
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("volume %s: remove %s: %w", name, path, err)
		}
	}
	delete(idx.Images, name)
	if len(idx.Images) == 0 {
		idx.Folder = nil
	}
	return s.write(idx)
}

// SetUUID records uuid, a lowercase version-4 UUID, as name's
// filesystem UUID. An unknown name is an error wrapping fs.ErrNotExist.
func (s *Store) SetUUID(name, uuid string) error {
	if !uuidRE.MatchString(uuid) {
		return fmt.Errorf("volume %s: %q is not a lowercase version-4 UUID", name, uuid)
	}
	if err := checkName(name); err != nil {
		return err
	}
	idx, onDisk, err := s.load()
	if err != nil {
		return err
	}
	if err := s.requireImage(idx, onDisk, name); err != nil {
		return err
	}
	e := idx.Images[name]
	e.UUID = uuid
	idx.Images[name] = e
	return s.write(idx)
}

// MarkReady records that the guest finished setting name's image up.
// An unknown or pending name is an error wrapping fs.ErrNotExist.
func (s *Store) MarkReady(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	idx, onDisk, err := s.load()
	if err != nil {
		return err
	}
	if err := s.requireImage(idx, onDisk, name); err != nil {
		return err
	}
	e := idx.Images[name]
	e.Ready = true
	idx.Images[name] = e
	return s.write(idx)
}

// requireImage fails unless name has an entry and its image exists.
func (s *Store) requireImage(idx index, onDisk map[string]bool, name string) error {
	if err := s.requireEntry(idx, name); err != nil {
		return err
	}
	if !onDisk[name] {
		return fmt.Errorf("volume %s: %s does not exist yet: %w", name, s.imagePath(name), fs.ErrNotExist)
	}
	return nil
}

func (s *Store) requireEntry(idx index, name string) error {
	if _, ok := idx.Images[name]; !ok {
		return fmt.Errorf("volume %s: no image at %s: %w", name, s.imagePath(name), fs.ErrNotExist)
	}
	return nil
}

func checkName(name string) error {
	if !schema.ValidVolumeName(name) {
		return fmt.Errorf("volume %q: not a valid repo or volume name", name)
	}
	return nil
}

func (s *Store) imagePath(name string) string {
	return filepath.Join(s.dir, name+imageExt)
}

// names returns the index's image names, sorted.
func (idx index) names() []string {
	names := make([]string, 0, len(idx.Images))
	for n := range idx.Images {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// stat reads name's image from disk.
func (s *Store) stat(name string, e entry) (Image, error) {
	path := s.imagePath(name)
	fi, err := os.Stat(path)
	if err != nil {
		return Image{}, fmt.Errorf("volume %s: stat %s: %w", name, path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return Image{}, fmt.Errorf("volume %s: stat %s: no block count (%T)", name, path, fi.Sys())
	}
	return Image{Name: name, Path: path, UUID: e.UUID, CapBytes: fi.Size(), AllocatedBytes: st.Blocks * 512, Ready: e.Ready}, nil
}

// load reads the index and the set of images on disk. An image without
// an entry is an error; an entry without an image is a pending entry,
// which onDisk leaves out. A missing index is an empty one.
func (s *Store) load() (index, map[string]bool, error) {
	indexPath := filepath.Join(s.dir, indexFile)
	var idx index
	b, err := os.ReadFile(indexPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		idx.Images = map[string]entry{}
	case err != nil:
		return index{}, nil, fmt.Errorf("volume images: read %s: %w", indexPath, err)
	default:
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&idx); err != nil {
			return index{}, nil, fmt.Errorf("volume images: parse %s: %w", indexPath, err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return index{}, nil, fmt.Errorf("volume images: parse %s: content after the index object", indexPath)
		}
		if idx.Images == nil {
			return index{}, nil, fmt.Errorf("volume images: %s has no images object", indexPath)
		}
		if f := idx.Folder; f != nil && (f.Key == "" || f.Path == "") {
			return index{}, nil, fmt.Errorf("volume images: %s records a folder with no key or path", indexPath)
		}
	}
	names := idx.names()
	for _, name := range names {
		if !schema.ValidVolumeName(name) {
			return index{}, nil, fmt.Errorf("volume images: %s records %q, not a valid repo or volume name", indexPath, name)
		}
		if e := idx.Images[name]; !uuidRE.MatchString(e.UUID) {
			return index{}, nil, fmt.Errorf("volume images: %s records %q for %s, not a lowercase version-4 UUID", indexPath, e.UUID, name)
		}
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return index{}, nil, fmt.Errorf("volume images: list %s: %w", s.dir, err)
	}
	onDisk := map[string]bool{}
	for _, de := range entries {
		name, ok := strings.CutSuffix(de.Name(), imageExt)
		if !ok {
			continue
		}
		if _, ok := idx.Images[name]; !ok {
			return index{}, nil, fmt.Errorf("volume images: %s has no entry in %s", filepath.Join(s.dir, de.Name()), indexPath)
		}
		onDisk[name] = true
	}
	return idx, onDisk, nil
}

// write replaces the index atomically.
func (s *Store) write(idx index) error {
	return s.writeFile(indexFile, idx)
}

// RecordBoot records disks, in attach order, as the disks the project's
// VM is started with, replacing any earlier record. A start calls it
// before the VM boots: which disk the guest sees at each position is
// read back from it, never from a config approved since.
func (s *Store) RecordBoot(disks []BootDisk) error {
	if err := checkBoot(disks); err != nil {
		return fmt.Errorf("volume images: record the disks the VM starts with: %w", err)
	}
	return s.writeFile(bootFile, bootRecord{Disks: append([]BootDisk{}, disks...)})
}

// Boot returns the disks the project's VM was started with, in attach
// order, and false when there is no record: no start has recorded one
// since the last ClearBoot.
func (s *Store) Boot() ([]BootDisk, bool, error) {
	path := filepath.Join(s.dir, bootFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("volume images: read %s: %w", path, err)
	}
	var rec bootRecord
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return nil, false, fmt.Errorf("volume images: parse %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("volume images: parse %s: content after the record", path)
	}
	if rec.Disks == nil {
		return nil, false, fmt.Errorf("volume images: %s has no disks list", path)
	}
	if err := checkBoot(rec.Disks); err != nil {
		return nil, false, fmt.Errorf("volume images: %s: %w", path, err)
	}
	return rec.Disks, true, nil
}

// ClearBoot removes the record of the disks the VM was started with,
// once it has stopped. No record is not an error.
func (s *Store) ClearBoot() error {
	path := filepath.Join(s.dir, bootFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("volume images: remove %s: %w", path, err)
	}
	return nil
}

// checkBoot fails unless every disk has a valid name no other disk
// has, a UUID in the index's form and a positive size.
func checkBoot(disks []BootDisk) error {
	seen := map[string]bool{}
	for _, d := range disks {
		if err := checkName(d.Name); err != nil {
			return err
		}
		if seen[d.Name] {
			return fmt.Errorf("volume %s: listed twice", d.Name)
		}
		seen[d.Name] = true
		if !uuidRE.MatchString(d.UUID) {
			return fmt.Errorf("volume %s: %q is not a lowercase version-4 UUID", d.Name, d.UUID)
		}
		if d.CapBytes <= 0 {
			return fmt.Errorf("volume %s: size %d bytes is not positive", d.Name, d.CapBytes)
		}
	}
	return nil
}

// writeFile replaces the store's file name with v as JSON, atomically:
// a temp file in the same directory, synced, renamed over it.
func (s *Store) writeFile(name string, v any) error {
	path := filepath.Join(s.dir, name)
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("volume images: encode %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(s.dir, "."+name+".*")
	if err != nil {
		return fmt.Errorf("volume images: write %s: %w", path, err)
	}
	_, err = tmp.Write(append(b, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		if rmErr := os.Remove(tmp.Name()); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("volume images: write %s: %w (and remove %s: %v)", path, err, tmp.Name(), rmErr)
		}
		return fmt.Errorf("volume images: write %s: %w", path, err)
	}
	return nil
}

// newUUID returns a random lowercase version-4 UUID (RFC 9562).
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("volume images: new UUID: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
