// Package syncguardtest provides a fake guest that answers syncguard's
// guest scripts from a local directory.
package syncguardtest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// WriteTree materializes files under root. A key ending in "/" is a
// directory; a value starting with "->" is a symlink to the rest; a
// key ending in "*" is an executable file (the "*" is not part of the
// name).
func WriteTree(t testing.TB, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		var err error
		switch {
		case strings.HasSuffix(name, "/"):
			err = os.MkdirAll(filepath.Join(root, name), 0o755)
		case strings.HasPrefix(content, "->"):
			p := filepath.Join(root, name)
			if err = os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
				err = os.Symlink(strings.TrimPrefix(content, "->"), p)
			}
		default:
			mode := os.FileMode(0o644)
			if strings.HasSuffix(name, "*") {
				name = strings.TrimSuffix(name, "*")
				mode = 0o755
			}
			p := filepath.Join(root, name)
			if err = os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
				if err = os.WriteFile(p, []byte(content), mode); err == nil {
					err = os.Chmod(p, mode)
				}
			}
		}
		if err != nil {
			t.Fatalf("syncguardtest: write %s: %v", name, err)
		}
	}
}

var hashBlobRE = regexp.MustCompile(`(?s)<<'DEVM_PATHS'[^\n]*\n(.*?)\nDEVM_PATHS`)

// Guest answers syncguard's guest scripts from the local directory
// Root, in the exact wire format the real scripts produce on the guest
// (GNU find -printf for the listing, `sha256sum -z` for hashes). Any
// other script succeeds with no output. Hashed records every path the
// guard asked to hash.
type Guest struct {
	T      testing.TB
	Root   string
	Hashed []string
}

// Exec is a syncguard.RunScript.
func (g *Guest) Exec(script string) (string, string, int, error) {
	switch {
	case strings.Contains(script, "find . -mindepth 1 -printf"):
		return g.listing(), "", 0, nil
	case strings.Contains(script, "sha256sum -z"):
		return g.hashes(script), "", 0, nil
	case strings.Contains(script, "ls -A"):
		ents, err := os.ReadDir(g.Root)
		if os.IsNotExist(err) || len(ents) == 0 {
			return "empty\n", "", 0, nil
		}
		g.check(err)
		return "populated\n", "", 0, nil
	}
	return "", "", 0, nil
}

func (g *Guest) check(err error) {
	g.T.Helper()
	if err != nil {
		g.T.Fatalf("syncguardtest: %v", err)
	}
}

// listing renders Root as `find . -mindepth 1 -printf
// '%y\0%m\0%s\0%l\0%P\0'` would.
func (g *Guest) listing() string {
	if _, err := os.Stat(g.Root); os.IsNotExist(err) {
		return ""
	}
	var out strings.Builder
	g.check(filepath.WalkDir(g.Root, func(p string, _ os.DirEntry, err error) error {
		if err != nil || p == g.Root {
			return err
		}
		rel, err := filepath.Rel(g.Root, p)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		y, target := "f", ""
		switch {
		case info.IsDir():
			y = "d"
		case info.Mode()&os.ModeSymlink != 0:
			y = "l"
			if target, err = os.Readlink(p); err != nil {
				return err
			}
		}
		fmt.Fprintf(&out, "%s\x00%o\x00%d\x00%s\x00%s\x00", y, info.Mode().Perm(), info.Size(), target, rel)
		return nil
	}))
	return out.String()
}

func (g *Guest) hashes(script string) string {
	m := hashBlobRE.FindStringSubmatch(script)
	if m == nil {
		g.T.Fatalf("syncguardtest: hash script carries no path blob:\n%s", script)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(m[1], "\n", ""))
	g.check(err)
	var out strings.Builder
	for _, p := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		g.Hashed = append(g.Hashed, p)
		b, err := os.ReadFile(filepath.Join(g.Root, p))
		g.check(err)
		sum := sha256.Sum256(b)
		fmt.Fprintf(&out, "%s  %s\x00", hex.EncodeToString(sum[:]), p)
	}
	return out.String()
}
