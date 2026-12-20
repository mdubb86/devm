package syncguard

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/shellquote"
)

// Every guest script receives its root as $1 through a quoted
// "set --" preamble, so the path is never spliced into script text.
func withRoot(root, body string) string {
	return fmt.Sprintf("set -- %s\n%s", shellquote.Quote(root), body)
}

// guestListBody prints one NUL-terminated record per entry beneath the
// root: type letter, octal permissions, size, symlink target, and the
// path relative to the root. NUL is the one byte a path cannot hold,
// so every field survives intact. A missing root prints nothing.
const guestListBody = `set -euo pipefail
[ -d "$1" ] || exit 0
cd "$1"
find . -mindepth 1 -printf '%y\0%m\0%s\0%l\0%P\0'
`

func guestListScript(root string) string { return withRoot(root, guestListBody) }

const guestListFields = 5

func listGuest(exec RunScript, root string) (tree, error) {
	stdout, err := runGuest(exec, guestListScript(root), "list guest "+root)
	if err != nil {
		return nil, err
	}
	return parseGuestList(stdout)
}

// MaxGuestEntries is the most entries a guest listing may hold, ignored
// ones included, past which the guard fails rather than build a tree
// for it. A large repo with installed dependencies is a few hundred
// thousand entries; the guest writes the listing, so the host bounds
// what it keeps.
const MaxGuestEntries = 4_000_000

// TooManyEntriesError is a guest listing with more than Limit entries.
type TooManyEntriesError struct {
	Limit int
}

func (e *TooManyEntriesError) Error() string {
	return fmt.Sprintf("syncguard: the guest listing holds more than %d entries, the most the guard compares", e.Limit)
}

func parseGuestList(stdout string) (tree, error) {
	return parseGuestListCapped(stdout, MaxGuestEntries)
}

// parseGuestListCapped reads the NUL-separated records of stdout in
// place, field by field, so the host holds the listing once and no
// slice of every field; past maxEntries records it fails.
func parseGuestListCapped(stdout string, maxEntries int) (tree, error) {
	t := tree{}
	rest := stdout
	var fields [guestListFields]string
	for records := 0; rest != ""; records++ {
		if records == maxEntries {
			return nil, &TooManyEntriesError{Limit: maxEntries}
		}
		for i := range fields {
			end := strings.IndexByte(rest, 0)
			if end < 0 {
				return nil, fmt.Errorf("syncguard: guest listing ends inside a record")
			}
			fields[i], rest = rest[:end], rest[end+1:]
		}
		typ, perm, size, target, p := fields[0], fields[1], fields[2], fields[3], fields[4]
		mode, err := strconv.ParseUint(perm, 8, 32)
		if err != nil {
			return nil, fmt.Errorf("syncguard: guest listing %q: permissions %q: %w", p, perm, err)
		}
		e := entry{}
		switch typ {
		case "f":
			e.kind = kindFile
			e.executable = mode&0o111 != 0
			if e.size, err = strconv.ParseInt(size, 10, 64); err != nil {
				return nil, fmt.Errorf("syncguard: guest listing %q: size %q: %w", p, size, err)
			}
		case "d":
			e.kind = kindDir
		case "l":
			e.kind = kindSymlink
			e.target = target
		case "s", "p", "c", "b":
			e.kind = kindOther
		default:
			return nil, fmt.Errorf("syncguard: guest listing %q: unknown file type %q", p, typ)
		}
		t[p] = e
	}
	return t, nil
}

// guestHashBody hashes the NUL-separated relative paths carried
// base64-encoded in a heredoc. `sha256sum -z` NUL-terminates each
// "<hash>  <path>" line and writes the path unescaped.
const guestHashBody = `set -euo pipefail
cd "$1"
base64 -d <<'DEVM_PATHS' | xargs -0 -r sha256sum -z --
%s
DEVM_PATHS
`

func guestHashScript(root string, paths []string) string {
	blob := base64.StdEncoding.EncodeToString([]byte(strings.Join(paths, "\x00") + "\x00"))
	return withRoot(root, fmt.Sprintf(guestHashBody, wrap(blob, 76)))
}

func wrap(s string, width int) string {
	var b strings.Builder
	for len(s) > width {
		b.WriteString(s[:width])
		b.WriteByte('\n')
		s = s[width:]
	}
	b.WriteString(s)
	return b.String()
}

func hashGuest(exec RunScript, root string, paths []string) (map[string]string, error) {
	stdout, err := runGuest(exec, guestHashScript(root, paths), "hash guest "+root)
	if err != nil {
		return nil, err
	}
	return parseGuestHashes(stdout)
}

const sha256HexLen = 64

func parseGuestHashes(stdout string) (map[string]string, error) {
	out := map[string]string{}
	if stdout == "" {
		return out, nil
	}
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\x00"), "\x00") {
		if len(line) < sha256HexLen+3 || line[sha256HexLen:sha256HexLen+2] != "  " {
			return nil, fmt.Errorf("syncguard: unexpected guest hash line %q", line)
		}
		out[line[sha256HexLen+2:]] = line[:sha256HexLen]
	}
	return out, nil
}

const guestEmptyBody = `set -euo pipefail
if [ ! -d "$1" ] || [ -z "$(ls -A "$1")" ]; then echo empty; else echo populated; fi
`

func guestEmptyScript(root string) string { return withRoot(root, guestEmptyBody) }

// GuestEmpty reports whether the guest directory root has no entries
// at all, ignored or not. A missing root is empty.
func GuestEmpty(exec RunScript, root string) (bool, error) {
	stdout, err := runGuest(exec, guestEmptyScript(root), "check guest "+root)
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(stdout) {
	case "empty":
		return true, nil
	case "populated":
		return false, nil
	}
	return false, fmt.Errorf("syncguard: check guest %s: unexpected output %q", root, stdout)
}

func runGuest(exec RunScript, script, what string) (string, error) {
	stdout, stderr, code, err := exec(script)
	if err != nil {
		return "", fmt.Errorf("syncguard: %s: %w", what, err)
	}
	if code != 0 {
		return "", fmt.Errorf("syncguard: %s: exit %d: %s", what, code, strings.TrimSpace(stderr))
	}
	return stdout, nil
}
