package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

func TestParseCpArg(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    cpArg
		wantErr string
	}{
		{"colon-only", ":/etc/foo", cpArg{Remote: true, Path: "/etc/foo"}, ""},
		{"colon-only-nested", ":/var/lib/x/y.log", cpArg{Remote: true, Path: "/var/lib/x/y.log"}, ""},
		{"project prefix", "buzztrack:/root/dump.sql", cpArg{Remote: true, Project: "buzztrack", Path: "/root/dump.sql"}, ""},
		{"local absolute", "/tmp/foo.txt", cpArg{Path: "/tmp/foo.txt"}, ""},
		{"local relative", "foo.txt", cpArg{Path: "foo.txt"}, ""},
		{"local with dot slash", "./foo.txt", cpArg{Path: "./foo.txt"}, ""},
		{"local with colon disambiguated", "./foo:bar", cpArg{Path: "./foo:bar"}, ""},
		{"stdin/stdout sentinel", "-", cpArg{Path: "-"}, ""},
		{"empty", "", cpArg{}, "empty path"},
		{"colon-only-empty", ":", cpArg{}, `":" prefix requires`},
		{"colon-only-relative", ":relative/path", cpArg{}, "guest path must be absolute"},
		{"project prefix relative", "proj:relative/path", cpArg{}, "guest path must be absolute"},
		{"project prefix empty path", "proj:", cpArg{}, `missing a path after ":"`},
		{"guest root", ":/", cpArg{}, "not /"},
		{"project guest root", "proj://.", cpArg{}, "not /"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCpArg(tc.in)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestResolveDirection(t *testing.T) {
	local := cpArg{Path: "foo.txt"}
	remote := cpArg{Remote: true, Path: "/etc/foo"}
	remoteProj := cpArg{Remote: true, Project: "buzz", Path: "/etc/foo"}

	cases := []struct {
		name    string
		src     cpArg
		dst     cpArg
		want    direction
		wantErr string
	}{
		{"local → remote", local, remote, directionUpload, ""},
		{"remote → local", remote, local, directionDownload, ""},
		{"local → remote (proj)", local, remoteProj, directionUpload, ""},
		{"remote (proj) → local", remoteProj, local, directionDownload, ""},
		{"both remote", remote, remoteProj, 0, "does not support guest-to-guest"},
		{"both local", local, local, 0, "use plain `cp`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDirection(tc.src, tc.dst)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// tarRoundTrip writes src as a cp tar stream with root entry root and
// extracts it to dst, through the functions upload and download use.
func tarRoundTrip(t *testing.T, src, root, dst string) error {
	t.Helper()
	entries, err := planCpTar(src, root)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	require.NoError(t, writeCpTar(&buf, entries))
	return extractCpTar(&buf, dst)
}

func writeFileMode(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(p, []byte(content), mode))
	require.NoError(t, os.Chmod(p, mode))
}

// fileMode is p's permission bits plus setuid, setgid and sticky.
func fileMode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	require.NoError(t, err)
	return fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
}

func TestCpTar_FileRoundTrip_KeepsMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o600, 0o666} {
		src := filepath.Join(t.TempDir(), "src")
		writeFileMode(t, src, "content "+mode.String(), mode)
		dst := filepath.Join(t.TempDir(), "dst")

		require.NoError(t, tarRoundTrip(t, src, "dst", dst))

		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, "content "+mode.String(), string(got))
		assert.Equal(t, mode, fileMode(t, dst))
	}
}

func TestCpTar_DirRoundTrip(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub", "empty"), 0o755))
	writeFileMode(t, filepath.Join(src, "run.sh"), "#!/bin/sh\n", 0o755)
	writeFileMode(t, filepath.Join(src, "sub", "secret"), "s", 0o600)
	require.NoError(t, os.Symlink("../run.sh", filepath.Join(src, "sub", "link")))
	require.NoError(t, os.Chmod(filepath.Join(src, "sub"), 0o750))
	dst := filepath.Join(t.TempDir(), "out")

	require.NoError(t, tarRoundTrip(t, src, "out", dst))

	got, err := os.ReadFile(filepath.Join(dst, "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n", string(got))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, filepath.Join(dst, "run.sh")))
	assert.Equal(t, os.FileMode(0o600), fileMode(t, filepath.Join(dst, "sub", "secret")))
	assert.Equal(t, os.FileMode(0o750), fileMode(t, filepath.Join(dst, "sub")))
	assert.DirExists(t, filepath.Join(dst, "sub", "empty"))
	target, err := os.Readlink(filepath.Join(dst, "sub", "link"))
	require.NoError(t, err)
	assert.Equal(t, "../run.sh", target)
}

// Only permission bits cross, either way: setuid, setgid and sticky
// are dropped.
func TestCpTar_CarriesOnlyPermissionBits(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	writeFileMode(t, src, "x", 0o755|fs.ModeSetuid)
	require.Equal(t, 0o755|fs.ModeSetuid, fileMode(t, src), "the test needs a setuid source")
	entries, err := planCpTar(src, "out")
	require.NoError(t, err)
	assert.Equal(t, int64(0o755), entries[0].hdr.Mode)

	dst := filepath.Join(t.TempDir(), "out")
	require.NoError(t, extractCpTar(tarOf(t, &tar.Header{Name: "out", Typeflag: tar.TypeReg, Mode: 0o4755}), dst))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, dst))
}

// tarOf is a tar stream of entries; a regular file's content is zeros.
func tarOf(t *testing.T, entries ...*tar.Header) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		require.NoError(t, tw.WriteHeader(h))
		if h.Typeflag == tar.TypeReg {
			_, err := tw.Write(make([]byte, h.Size))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return &buf
}

func TestCpTar_RefusesEscapingEntry(t *testing.T) {
	root := &tar.Header{Name: "out/", Typeflag: tar.TypeDir, Mode: 0o755}
	for name, entries := range map[string][]*tar.Header{
		"dot-dot":           {root, {Name: "out/../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"absolute":          {root, {Name: "/tmp/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"another root":      {root, {Name: "other/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"through a symlink": {root, {Name: "out/l", Typeflag: tar.TypeSymlink, Linkname: ".."}, {Name: "out/l/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"nested root":       {{Name: "a/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"dot-dot root":      {{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(parent, "sub"), 0o755))
			err := extractCpTar(tarOf(t, entries...), filepath.Join(parent, "sub", "out"))
			require.Error(t, err)
			assert.NoFileExists(t, filepath.Join(parent, "sub", "evil"))
			assert.NoFileExists(t, filepath.Join(parent, "evil"))
			assert.NoFileExists(t, "/tmp/evil")
		})
	}
}

// A directory entry over a symlink the stream made is refused, and the
// directory the link points at keeps its mode.
func TestCpTar_RefusesDirEntryOverASymlink(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.Chmod(outside, 0o700))
	err := extractCpTar(tarOf(t,
		&tar.Header{Name: "out/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "out/l", Typeflag: tar.TypeSymlink, Linkname: outside},
		&tar.Header{Name: "out/l/", Typeflag: tar.TypeDir, Mode: 0o777},
	), filepath.Join(t.TempDir(), "out"))
	require.Error(t, err)
	assert.Equal(t, os.FileMode(0o700), fileMode(t, outside))
}

func TestCpTar_RefusesDeviceFile(t *testing.T) {
	src := t.TempDir()
	fifo := filepath.Join(src, "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o644))
	_, err := planCpTar(src, "out")
	require.Error(t, err)
	assert.Contains(t, err.Error(), fifo)
	assert.Contains(t, err.Error(), "named pipe")
}

// A file that changed size since the plan fails, grown or shrunk.
func TestCopyFileInto_FailsWhenTheFileChangedSize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, []byte("12345"), 0o644))
	require.NoError(t, copyFileInto(io.Discard, p, 5))
	for _, planned := range []int64{3, 8} {
		err := copyFileInto(io.Discard, p, planned)
		require.Error(t, err, "planned %d", planned)
		assert.Contains(t, err.Error(), p)
	}
}

// guestRun is what a script did under guestShell.
type guestRun struct {
	stdout []byte
	stderr string
	sudo   string // the sudo shim's log, a line per call
	tar    string // the tar shim's log, a line per call
	err    error
}

// guestCmd is a guestSSH that runs each script under a local sh standing
// in for the guest, with a strict umask, and shims first on PATH:
//   - sudo logs each call and runs its command, first making unlock
//     readable and writable, as root could;
//   - tar logs each call and runs macOS tar without
//     --hard-dereference, which only the guest's GNU tar has.
//
// It returns the guestSSH and the paths of the sudo and tar logs.
func guestCmd(t *testing.T, unlock string) (ssh guestSSH, sudoLog, tarLog string) {
	t.Helper()
	bin := t.TempDir()
	sudoLog, tarLog = filepath.Join(bin, "sudo.log"), filepath.Join(bin, "tar.log")
	shims := map[string]string{
		"sudo": "#!/bin/sh\necho \"$*\" >> \"$SUDO_LOG\"\n[ \"$1\" = -n ] && shift\n[ -n \"$SUDO_UNLOCK\" ] && chmod -R u+rwX \"$SUDO_UNLOCK\"\nexec \"$@\"\n",
		"tar":  "#!/bin/sh\necho \"$*\" >> \"$TAR_LOG\"\nfor a do shift; [ \"$a\" = --hard-dereference ] || set -- \"$@\" \"$a\"; done\nexec /usr/bin/tar \"$@\"\n",
	}
	for name, body := range shims {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
	}
	// COPYFILE_DISABLE keeps macOS tar from adding AppleDouble entries,
	// which the guest's tar never writes.
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SUDO_LOG="+sudoLog, "TAR_LOG="+tarLog, "SUDO_UNLOCK="+unlock, "COPYFILE_DISABLE=1")
	return func(script string) *exec.Cmd {
		cmd := exec.Command("sh", "-c", "umask 077\n"+script)
		cmd.Env = env
		return cmd
	}, sudoLog, tarLog
}

// readLog is a shim's log, "" when the shim never ran.
func readLog(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(b)
}

// guestShell runs script through guestCmd with stdin.
func guestShell(t *testing.T, script string, stdin io.Reader, unlock string) guestRun {
	t.Helper()
	ssh, sudoLog, tarLog := guestCmd(t, unlock)
	cmd := ssh(script)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return guestRun{stdout: out.Bytes(), stderr: errb.String(), sudo: readLog(t, sudoLog), tar: readLog(t, tarLog), err: err}
}

// uploadTar is the cp tar stream of a file holding content with mode,
// with root entry root.
func uploadTar(t *testing.T, content string, mode os.FileMode, root string) io.Reader {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")
	writeFileMode(t, src, content, mode)
	entries, err := planCpTar(src, root)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, writeCpTar(&buf, entries))
	return &buf
}

// lockedDir is a new directory the test's user cannot write, made
// writable again at cleanup so it can be removed.
func lockedDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	require.NoError(t, os.Chmod(d, 0o555))
	t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	return d
}

func TestCpUploadScript_WritableDirNeedsNoSudo(t *testing.T) {
	d := t.TempDir()
	r := guestShell(t, cpUploadScript(filepath.Join(d, "out"), false), uploadTar(t, "hello", 0o640, "out"), "")
	require.NoError(t, r.err, r.stderr)
	got, err := os.ReadFile(filepath.Join(d, "out"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
	assert.Equal(t, os.FileMode(0o640), fileMode(t, filepath.Join(d, "out")))
	assert.Empty(t, r.sudo)
}

// The guest's umask does not strip an uploaded file's or directory's
// mode.
func TestCpUploadScript_KeepsModesUnderAStrictUmask(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.Chmod(src, 0o775))
	writeFileMode(t, filepath.Join(src, "shared"), "x", 0o666)
	entries, err := planCpTar(src, "tree")
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, writeCpTar(&buf, entries))
	d := t.TempDir()

	r := guestShell(t, cpUploadScript(filepath.Join(d, "tree"), false), &buf, "")

	require.NoError(t, r.err, r.stderr)
	assert.Equal(t, os.FileMode(0o775), fileMode(t, filepath.Join(d, "tree")))
	assert.Equal(t, os.FileMode(0o666), fileMode(t, filepath.Join(d, "tree", "shared")))
}

func TestCpUploadScript_UnwritableDirUsesSudo(t *testing.T) {
	d := lockedDir(t)
	r := guestShell(t, cpUploadScript(filepath.Join(d, "out"), false), uploadTar(t, "hello", 0o640, "out"), d)
	require.NoError(t, r.err, r.stderr)
	got, err := os.ReadFile(filepath.Join(d, "out"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
	assert.Contains(t, r.sudo, "-n tar -x -p --no-same-owner -f - -C "+d+"\n")
}

// A destination the devm user cannot write is replaced as root, even in
// a directory it can write.
func TestCpUploadScript_UnwritableDestinationUsesSudo(t *testing.T) {
	for _, raw := range []bool{false, true} {
		d := t.TempDir()
		dst := filepath.Join(d, "out")
		writeFileMode(t, dst, "old", 0o444)
		stdin := uploadTar(t, "new", 0o640, "out")
		if raw {
			stdin = strings.NewReader("new")
		}

		r := guestShell(t, cpUploadScript(dst, raw), stdin, dst)

		require.NoError(t, r.err, r.stderr)
		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, "new", string(got))
		assert.Contains(t, r.sudo, "-n true\n", "raw=%v", raw)
	}
}

func TestCpUploadScript_MissingParentFails(t *testing.T) {
	d := filepath.Join(t.TempDir(), "nope")
	for _, raw := range []bool{false, true} {
		r := guestShell(t, cpUploadScript(filepath.Join(d, "out"), raw), strings.NewReader(""), "")
		var exit *exec.ExitError
		require.ErrorAs(t, r.err, &exit)
		assert.Equal(t, 1, exit.ExitCode())
		assert.Equal(t, "devm cp: "+d+": no such directory in the guest\n", r.stderr)
	}
}

func TestCpUploadScript_QuotesThePath(t *testing.T) {
	d := filepath.Join(t.TempDir(), "with space's")
	require.NoError(t, os.Mkdir(d, 0o755))
	dst := filepath.Join(d, "it's a $file")
	r := guestShell(t, cpUploadScript(dst, false), uploadTar(t, "tar", 0o640, "it's a $file"), "")
	require.NoError(t, r.err, r.stderr)
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "tar", string(got))
}

func TestCpUploadScript_Raw(t *testing.T) {
	d := filepath.Join(t.TempDir(), "with space's")
	require.NoError(t, os.Mkdir(d, 0o755))
	dst := filepath.Join(d, "it's raw")
	r := guestShell(t, cpUploadScript(dst, true), strings.NewReader("raw bytes"), "")
	require.NoError(t, r.err, r.stderr)
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "raw bytes", string(got))
	assert.Empty(t, r.sudo)

	locked := lockedDir(t)
	r = guestShell(t, cpUploadScript(filepath.Join(locked, "it's raw"), true), strings.NewReader("as root"), locked)
	require.NoError(t, r.err, r.stderr)
	got, err = os.ReadFile(filepath.Join(locked, "it's raw"))
	require.NoError(t, err)
	assert.Equal(t, "as root", string(got))
	assert.NotEmpty(t, r.sudo)
}

// realDir is p's directory with symlinks resolved, as readlink -f
// gives it (macOS's /var is /private/var).
func realDir(t *testing.T, p string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(filepath.Dir(p))
	require.NoError(t, err)
	return d
}

// downloadTo runs cpDownloadScript for src under guestShell and
// extracts its stream to dst.
func downloadTo(t *testing.T, src, dst, unlock string) guestRun {
	t.Helper()
	r := guestShell(t, cpDownloadScript(src, false), nil, unlock)
	require.NoError(t, r.err, r.stderr)
	require.NoError(t, extractCpTar(bytes.NewReader(r.stdout), dst))
	return r
}

func TestCpDownloadScript_ReadableNeedsNoSudo(t *testing.T) {
	src := filepath.Join(t.TempDir(), "with space's", "it's a $file")
	require.NoError(t, os.Mkdir(filepath.Dir(src), 0o755))
	writeFileMode(t, src, "from guest", 0o755)
	dst := filepath.Join(t.TempDir(), "got")

	r := downloadTo(t, src, dst, "")

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "from guest", string(got))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, dst))
	assert.Empty(t, r.sudo)
}

// A directory downloads with its inner symlinks as links, and the
// guest's tar dereferences hard links into regular files.
func TestCpDownloadScript_Directory(t *testing.T) {
	src := filepath.Join(t.TempDir(), "tree")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "empty"), 0o755))
	writeFileMode(t, filepath.Join(src, "run.sh"), "x", 0o755)
	require.NoError(t, os.Symlink("run.sh", filepath.Join(src, "link")))
	dst := filepath.Join(t.TempDir(), "got")

	r := downloadTo(t, src, dst, "")

	got, err := os.ReadFile(filepath.Join(dst, "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, "x", string(got))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, filepath.Join(dst, "run.sh")))
	assert.DirExists(t, filepath.Join(dst, "empty"))
	target, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	assert.Equal(t, "run.sh", target)
	assert.Contains(t, r.tar, "-c --hard-dereference -f - -C "+realDir(t, src)+" -- tree\n")
}

// A symlink named as the source downloads as what it points at.
func TestCpDownloadScript_FollowsASymlinkedRoot(t *testing.T) {
	dir := t.TempDir()
	writeFileMode(t, filepath.Join(dir, "real"), "target", 0o640)
	require.NoError(t, os.Symlink("real", filepath.Join(dir, "link")))
	dst := filepath.Join(t.TempDir(), "got")

	downloadTo(t, filepath.Join(dir, "link"), dst, "")

	fi, err := os.Lstat(dst)
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular(), "got %v", fi.Mode())
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "target", string(got))
	assert.Equal(t, os.FileMode(0o640), fileMode(t, dst))
}

func TestCpDownloadScript_UnreadableUsesSudo(t *testing.T) {
	src := filepath.Join(t.TempDir(), "secret")
	writeFileMode(t, src, "root only", 0o000)
	dst := filepath.Join(t.TempDir(), "got")

	r := downloadTo(t, src, dst, src)

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "root only", string(got))
	assert.Contains(t, r.sudo, "-n sh -c ")
	assert.Contains(t, r.tar, "-c --hard-dereference -f - -C "+realDir(t, src)+" -- secret\n")
}

func TestCpDownloadScript_MissingParentFails(t *testing.T) {
	d := filepath.Join(t.TempDir(), "nope")
	for _, raw := range []bool{false, true} {
		r := guestShell(t, cpDownloadScript(filepath.Join(d, "x"), raw), nil, "")
		var exit *exec.ExitError
		require.ErrorAs(t, r.err, &exit)
		assert.Equal(t, 1, exit.ExitCode())
		assert.Equal(t, "devm cp: "+d+": no such directory in the guest\n", r.stderr)
	}
}

func TestCpDownloadScript_Raw(t *testing.T) {
	src := filepath.Join(t.TempDir(), "with space's", "it's raw")
	require.NoError(t, os.Mkdir(filepath.Dir(src), 0o755))
	writeFileMode(t, src, "raw out", 0o644)
	r := guestShell(t, cpDownloadScript(src, true), nil, "")
	require.NoError(t, r.err, r.stderr)
	assert.Equal(t, "raw out", string(r.stdout))
	assert.Empty(t, r.sudo)

	require.NoError(t, os.Chmod(src, 0o000))
	r = guestShell(t, cpDownloadScript(src, true), nil, src)
	require.NoError(t, r.err, r.stderr)
	assert.Equal(t, "raw out", string(r.stdout))
	assert.NotEmpty(t, r.sudo)
}

// cpUpload and cpDownload run the real guest scripts end to end.
func TestCpUploadAndDownload_RoundTripThroughTheGuestScripts(t *testing.T) {
	ssh, _, _ := guestCmd(t, "")
	src := t.TempDir()
	writeFileMode(t, filepath.Join(src, "run.sh"), "#!/bin/sh\n", 0o755)
	guest := filepath.Join(t.TempDir(), "tree")
	require.NoError(t, cpUpload(ssh, src, guest))
	back := filepath.Join(t.TempDir(), "back")
	require.NoError(t, cpDownload(ssh, guest, back))
	got, err := os.ReadFile(filepath.Join(back, "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n", string(got))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, filepath.Join(back, "run.sh")))
}

// fakeSSH is a guestSSH that ignores the script and runs shell instead.
func fakeSSH(shell string) guestSSH {
	return func(string) *exec.Cmd { return exec.Command("sh", "-c", shell) }
}

// A guest that fails while the Mac still writes breaks the pipe; the
// guest's stderr is the error.
func TestCpUpload_GuestFailureIsTheError(t *testing.T) {
	src := filepath.Join(t.TempDir(), "big")
	require.NoError(t, os.WriteFile(src, make([]byte, 4<<20), 0o644))
	err := cpUpload(fakeSSH("echo 'tar: boom' >&2; exit 2"), src, "/x/big")
	require.Error(t, err)
	assert.Equal(t, "tar: boom", err.Error())
}

// A failure on the Mac side is the error, not the guest's complaint
// about the stream it cut short.
func TestCpUpload_MacSideFailureWins(t *testing.T) {
	src := filepath.Join(t.TempDir(), "shrinks")
	require.NoError(t, os.WriteFile(src, []byte("planned content"), 0o644))
	ssh := guestSSH(func(string) *exec.Cmd {
		// The plan is made; the file shrinks before it is sent.
		require.NoError(t, os.WriteFile(src, []byte("x"), 0o644))
		return exec.Command("sh", "-c", "cat > /dev/null; echo 'tar: unexpected EOF' >&2; exit 2")
	})
	err := cpUpload(ssh, src, "/x/shrinks")
	require.Error(t, err)
	assert.Contains(t, err.Error(), src)
	assert.NotContains(t, err.Error(), "unexpected EOF")
}

// A guest that sends nothing says why on stderr, and that is the error.
func TestCpDownload_EmptyStreamTakesTheGuestsError(t *testing.T) {
	ssh, _, _ := guestCmd(t, "")
	d := filepath.Join(t.TempDir(), "nope")
	err := cpDownload(ssh, filepath.Join(d, "x"), filepath.Join(t.TempDir(), "got"))
	require.Error(t, err)
	assert.Equal(t, "devm cp: "+d+": no such directory in the guest", err.Error())
}

// A stream the extractor refuses stops the copy at once: ssh is killed
// rather than waited on, and the guest's stderr is reported with the
// refusal.
func TestCpDownload_ExtractErrorKillsAndReports(t *testing.T) {
	stream := filepath.Join(t.TempDir(), "evil.tar")
	b, err := io.ReadAll(tarOf(t,
		&tar.Header{Name: "out/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "out/../evil", Typeflag: tar.TypeReg, Mode: 0o644},
	))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(stream, b, 0o644))
	start := time.Now()

	err = cpDownload(fakeSSH("echo note >&2; cat '"+stream+"'; exec sleep 30"), "/x/out", filepath.Join(t.TempDir(), "out"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside")
	assert.Contains(t, err.Error(), "the guest said: note")
	assert.Less(t, time.Since(start), 10*time.Second, "ssh was waited on, not killed")
}

// serveFakeAttach serves, on identity.Prod's socket under a fresh HOME,
// a fake daemon whose /project/attach is attach and whose
// /project/resolve fails the test.
func serveFakeAttach(t *testing.T, attach http.HandlerFunc) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-cp-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/project/resolve", func(http.ResponseWriter, *http.Request) {
		t.Error("an explicit project is not resolved from the cwd")
	})
	mux.HandleFunc("/project/attach", attach)
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// `proj:/path` names the project itself: cp attaches to it through the
// daemon without resolving the cwd, and the daemon's refusal is the
// error, verbatim.
func TestCpExplicitProjectAttachesThroughTheDaemon(t *testing.T) {
	var attached []string
	serveFakeAttach(t, func(w http.ResponseWriter, r *http.Request) {
		req := &hostv1.AttachProjectRequest{}
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = protojson.Unmarshal(body, req)
		}
		if err != nil {
			t.Errorf("fake daemon: project/attach: %v", err)
		}
		attached = append(attached, req.GetProject())
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("not started — run `devm start`"))
	})

	src := filepath.Join(t.TempDir(), "x")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
	err := runE(cpCmd, []string{src, "proj:/x"})

	require.Error(t, err)
	assert.Equal(t, "not started — run `devm start`", err.Error())
	assert.Equal(t, []string{"proj"}, attached)
}

// cpCtrlCChildEnv marks the re-executed test binary that runs
// TestCpCtrlCDuringAttachAborts's cp, which ends in os.Exit.
const cpCtrlCChildEnv = "DEVM_TEST_CP_CTRL_C_CHILD"

// A Ctrl-C while cp waits on the attach aborts it as shell and exec do:
// "aborted", exit 130.
func TestCpCtrlCDuringAttachAborts(t *testing.T) {
	if os.Getenv(cpCtrlCChildEnv) == "1" {
		serveFakeAttach(t, func(w http.ResponseWriter, r *http.Request) {
			// The attach is in flight: the user presses Ctrl-C.
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
			<-r.Context().Done()
		})
		src := filepath.Join(t.TempDir(), "x")
		require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))
		err := runE(cpCmd, []string{src, "proj:/x"})
		t.Fatalf("cp returned instead of aborting: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestCpCtrlCDuringAttachAborts$")
	cmd.Env = append(os.Environ(), cpCtrlCChildEnv+"=1")
	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "output:\n%s", out)
	assert.Equal(t, 130, exitErr.ExitCode(), "output:\n%s", out)
	assert.Contains(t, string(out), "aborted")
}

// A source whose name starts with "-" is a name to the guest's tar, not
// an option.
func TestCpDownloadScript_DashNamedSource(t *testing.T) {
	src := filepath.Join(t.TempDir(), "-x")
	writeFileMode(t, src, "dash", 0o644)
	dst := filepath.Join(t.TempDir(), "got")

	downloadTo(t, src, dst, "")

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "dash", string(got))
}

// A directory downloaded onto an existing directory merges into it, as
// tar does: what was there stays, and the stream's files are added or
// replaced.
func TestCpTar_DirMergesIntoAnExistingDir(t *testing.T) {
	dst := t.TempDir()
	writeFileMode(t, filepath.Join(dst, "kept"), "kept", 0o644)
	writeFileMode(t, filepath.Join(dst, "replaced"), "old", 0o644)
	src := t.TempDir()
	writeFileMode(t, filepath.Join(src, "replaced"), "new", 0o644)
	writeFileMode(t, filepath.Join(src, "added"), "added", 0o644)

	require.NoError(t, tarRoundTrip(t, src, "out", dst))

	for name, want := range map[string]string{"kept": "kept", "replaced": "new", "added": "added"} {
		got, err := os.ReadFile(filepath.Join(dst, name))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), name)
	}
}

// Nothing is written below a root that is not a real directory: a
// symlink root would carry the writes (or a file's removal) outside dst,
// and a file root has no children.
func TestCpTar_RefusesEntriesBelowANonDirectoryRoot(t *testing.T) {
	planted := &tar.Header{Name: "out/planted", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}
	t.Run("symlink root", func(t *testing.T) {
		outside := t.TempDir()
		err := extractCpTar(tarOf(t,
			&tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside},
			planted,
		), filepath.Join(t.TempDir(), "out"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `refusing tar entry "out/planted": out is not a directory`)
		assert.NoFileExists(t, filepath.Join(outside, "planted"))
	})
	t.Run("symlink root over an existing file", func(t *testing.T) {
		outside := t.TempDir()
		writeFileMode(t, filepath.Join(outside, "planted"), "mine", 0o600)
		err := extractCpTar(tarOf(t,
			&tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside},
			planted,
		), filepath.Join(t.TempDir(), "out"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `refusing tar entry "out/planted": out is not a directory`)
		got, err := os.ReadFile(filepath.Join(outside, "planted"))
		require.NoError(t, err)
		assert.Equal(t, "mine", string(got))
		assert.Equal(t, os.FileMode(0o600), fileMode(t, filepath.Join(outside, "planted")))
	})
	t.Run("file root", func(t *testing.T) {
		parent := t.TempDir()
		err := extractCpTar(tarOf(t,
			&tar.Header{Name: "out", Typeflag: tar.TypeReg, Mode: 0o644},
			planted,
		), filepath.Join(parent, "out"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `refusing tar entry "out/planted": out is not a directory`)
		assert.NoFileExists(t, filepath.Join(parent, "out", "planted"))
	})
}
