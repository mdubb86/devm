// Package syncguard decides whether creating a fresh mutagen sync
// session between a Mac mirror and a guest path would overwrite data.
//
// A new session has no sync history, so mutagen copies one-sided paths
// to the other side and never deletes. The only loss is a path present
// on both sides that differs: devm makes the Mac mirror alpha and runs
// two-way-resolved, so the guest's copy is replaced by the Mac's. The
// guard compares the two sides, after applying the session's own
// ignore patterns, and reports exactly those paths.
package syncguard

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	mutagenignore "github.com/mutagen-io/mutagen/pkg/synchronization/core/ignore"
	mutagenpatterns "github.com/mutagen-io/mutagen/pkg/synchronization/core/ignore/mutagen"
)

// RunScript runs a bash script inside the guest as root and returns
// its stdout, stderr, exit code, and any transport error.
type RunScript = func(script string) (stdout, stderr string, exitCode int, err error)

// Conflict is one path the new session would overwrite in the guest.
type Conflict struct {
	Path   string
	Reason string
}

// Result is the outcome of Check. Entry counts are after ignore
// filtering.
type Result struct {
	MacEntries   int
	GuestEntries int
	// Hashed is the number of files present on both sides with equal
	// size and executability, whose contents were hashed and compared.
	Hashed    int
	Conflicts []Conflict
}

// OK reports whether the session can be created without overwriting
// anything in the guest.
func (r Result) OK() bool { return len(r.Conflicts) == 0 }

// reasonListLimit bounds how many conflicting paths Reason names.
const reasonListLimit = 10

// Reason describes the conflicts for an error message.
func (r Result) Reason() string {
	if r.OK() {
		return ""
	}
	n := len(r.Conflicts)
	shown := r.Conflicts
	if n > reasonListLimit {
		shown = shown[:reasonListLimit]
	}
	parts := make([]string, len(shown))
	for i, c := range shown {
		parts[i] = fmt.Sprintf("%s (%s)", c.Path, c.Reason)
	}
	noun := "paths"
	if n == 1 {
		noun = "path"
	}
	s := fmt.Sprintf("%d %s would be overwritten in the guest by the Mac copy: %s", n, noun, strings.Join(parts, ", "))
	if n > reasonListLimit {
		s += fmt.Sprintf(", and %d more", n-reasonListLimit)
	}
	return s
}

// Check compares the Mac mirror at macRoot with the guest directory at
// guestRoot, ignoring every path a session configured with ignores
// would ignore. A missing directory on either side counts as empty.
func Check(macRoot, guestRoot string, ignores []string, exec RunScript) (Result, error) {
	ignorer, err := mutagenpatterns.NewIgnorer(ignores)
	if err != nil {
		return Result{}, fmt.Errorf("syncguard: ignore patterns: %w", err)
	}

	mac, err := scanMac(macRoot)
	if err != nil {
		return Result{}, err
	}
	guest, err := listGuest(exec, guestRoot)
	if err != nil {
		return Result{}, err
	}
	mac = filterIgnored(mac, ignorer)
	guest = filterIgnored(guest, ignorer)

	conflicts, sameShape := compare(mac, guest)

	if len(sameShape) > 0 {
		guestHashes, err := hashGuest(exec, guestRoot, sameShape)
		if err != nil {
			return Result{}, err
		}
		for _, p := range sameShape {
			macHash, err := hashMacFile(macRoot, p)
			if err != nil {
				return Result{}, err
			}
			guestHash, ok := guestHashes[p]
			if !ok {
				return Result{}, fmt.Errorf("syncguard: guest hashed no entry for %q", p)
			}
			if macHash != guestHash {
				conflicts = append(conflicts, Conflict{Path: p, Reason: "content differs"})
			}
		}
	}

	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Path < conflicts[j].Path })
	return Result{
		MacEntries:   len(mac),
		GuestEntries: len(guest),
		Hashed:       len(sameShape),
		Conflicts:    conflicts,
	}, nil
}

// ---------- tree model ----------

type kind uint8

const (
	kindFile kind = iota + 1
	kindDir
	kindSymlink
	// kindOther is a socket, FIFO, or device: content mutagen does not
	// synchronize, recorded so a type clash with it is still reported.
	kindOther
)

func (k kind) String() string {
	switch k {
	case kindFile:
		return "file"
	case kindDir:
		return "directory"
	case kindSymlink:
		return "symlink"
	default:
		return "special file"
	}
}

type entry struct {
	kind kind
	size int64
	// executable mirrors mutagen's rule: any of the three execute
	// bits set, on a regular file.
	executable bool
	target     string
}

// tree maps a slash-separated path relative to the sync root to its
// entry. The root itself is never present.
type tree map[string]entry

// filterIgnored drops every path mutagen would not synchronize: one
// the ignorer marks ignored, or one beneath an ignored directory
// (mutagen does not descend into an ignored directory, so a negated
// pattern cannot bring its contents back).
func filterIgnored(t tree, ignorer mutagenignore.Ignorer) tree {
	excluded := make(map[string]bool, len(t))
	var isExcluded func(p string) bool
	isExcluded = func(p string) bool {
		if v, ok := excluded[p]; ok {
			return v
		}
		v := false
		if parent := path.Dir(p); parent != "." && isExcluded(parent) {
			v = true
		} else {
			status, _ := ignorer.Ignore(p, t[p].kind == kindDir)
			v = status == mutagenignore.IgnoreStatusIgnored
		}
		excluded[p] = v
		return v
	}
	out := make(tree, len(t))
	for p, e := range t {
		if !isExcluded(p) {
			out[p] = e
		}
	}
	return out
}

// compare returns the paths present on both sides whose type,
// executability, symlink target, or size differ, and the paths of
// regular files that agree on all of those and need a content hash to
// decide.
func compare(mac, guest tree) (conflicts []Conflict, sameShape []string) {
	for p, m := range mac {
		g, ok := guest[p]
		if !ok {
			continue
		}
		switch {
		case m.kind != g.kind:
			conflicts = append(conflicts, Conflict{Path: p, Reason: fmt.Sprintf("mac has a %s, guest has a %s", m.kind, g.kind)})
		case m.kind == kindSymlink && m.target != g.target:
			conflicts = append(conflicts, Conflict{Path: p, Reason: "symlink target differs"})
		case m.kind == kindFile && m.executable != g.executable:
			conflicts = append(conflicts, Conflict{Path: p, Reason: "executable bit differs"})
		case m.kind == kindFile && m.size != g.size:
			conflicts = append(conflicts, Conflict{Path: p, Reason: "content differs"})
		case m.kind == kindFile:
			sameShape = append(sameShape, p)
		}
	}
	sort.Strings(sameShape)
	return conflicts, sameShape
}

// ---------- Mac side ----------

// scanMac lists every entry beneath root without following symlinks.
// A missing root is an empty tree.
func scanMac(root string) (tree, error) {
	t := tree{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := entry{}
		switch mode := info.Mode(); {
		case mode.IsRegular():
			e.kind = kindFile
			e.size = info.Size()
			e.executable = mode.Perm()&0o111 != 0
		case mode.IsDir():
			e.kind = kindDir
		case mode&fs.ModeSymlink != 0:
			e.kind = kindSymlink
			if e.target, err = os.Readlink(p); err != nil {
				return err
			}
		default:
			e.kind = kindOther
		}
		t[filepath.ToSlash(rel)] = e
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return tree{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("syncguard: scan mac %s: %w", root, err)
	}
	return t, nil
}

func hashMacFile(root, rel string) (string, error) {
	f, err := os.Open(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", fmt.Errorf("syncguard: hash mac %s: %w", rel, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("syncguard: hash mac %s: %w", rel, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MacEmpty reports whether root has no entries at all, ignored or not.
// A missing root is empty.
func MacEmpty(root string) (bool, error) {
	ents, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("syncguard: read mac %s: %w", root, err)
	}
	return len(ents) == 0, nil
}
