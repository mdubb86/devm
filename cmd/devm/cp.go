package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/shellquote"
)

// cpArg is one parsed positional argument of `devm cp`. Exactly one
// of the two sides of a devm cp invocation is Remote=true — direction
// is inferred from which side wears the colon.
type cpArg struct {
	Remote  bool   // colon-prefixed (either `:/p` or `proj:/p`)
	Project string // explicit "proj" from "proj:/p"; empty for ":/p"
	Path    string // absolute path (guest side) or local path (host side)
}

// parseCpArg splits one positional argv token into its structured form.
// Recognised shapes:
//
//	":/absolute/path"            → Remote=true, Project="",   Path="/absolute/path"
//	"project:/absolute/path"     → Remote=true, Project="project", Path="/absolute/path"
//	"-"                          → Remote=false, Project="", Path="-" (stdin/stdout sentinel)
//	anything else                → Remote=false, Project="", Path=<as-is>
//
// A local path that happens to contain a colon must be disambiguated
// with a leading "./" (matches scp): "./foo:bar" is local, "foo:bar"
// would be misread as project "foo".
func parseCpArg(raw string) (cpArg, error) {
	if raw == "" {
		return cpArg{}, errors.New("empty path argument")
	}
	if raw == "-" {
		return cpArg{Path: "-"}, nil
	}
	if strings.HasPrefix(raw, ":") {
		p := raw[1:]
		if p == "" {
			return cpArg{}, errors.New(`":" prefix requires a path (got ":")`)
		}
		if err := checkGuestPath(raw, p); err != nil {
			return cpArg{}, err
		}
		return cpArg{Remote: true, Path: p}, nil
	}
	// A local path containing "/" before any ":" is unambiguously local
	// (matches scp). "./foo:bar" is local; "foo:bar" is project-scoped.
	if slash := strings.Index(raw, "/"); slash >= 0 {
		if colon := strings.Index(raw, ":"); colon < 0 || slash < colon {
			return cpArg{Path: raw}, nil
		}
	}
	if colon := strings.Index(raw, ":"); colon > 0 {
		project := raw[:colon]
		p := raw[colon+1:]
		if p == "" {
			return cpArg{}, fmt.Errorf(`"%s" is missing a path after ":"`, project)
		}
		if err := checkGuestPath(raw, p); err != nil {
			return cpArg{}, err
		}
		return cpArg{Remote: true, Project: project, Path: p}, nil
	}
	// No colon anywhere: pure local path.
	return cpArg{Path: raw}, nil
}

// checkGuestPath refuses a guest path p (from argument raw) that is not
// absolute, or is the guest's root, which cp cannot name as a result.
func checkGuestPath(raw, p string) error {
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("guest path must be absolute (got %q)", raw)
	}
	if path.Clean(p) == "/" {
		return fmt.Errorf("guest path must name a file or directory, not / (got %q)", raw)
	}
	return nil
}

// resolveDirection classifies a src/dst pair into upload / download /
// error. Both remote or both local is a usage error — devm cp isn't
// guest↔guest (cross-project) and isn't a host↔host cp replacement.
type direction int

const (
	directionUpload   direction = iota + 1 // host → guest
	directionDownload                      // guest → host
)

func resolveDirection(src, dst cpArg) (direction, error) {
	switch {
	case src.Remote && dst.Remote:
		return 0, errors.New("both src and dst are remote — devm cp does not support guest-to-guest copies")
	case !src.Remote && !dst.Remote:
		return 0, errors.New("neither src nor dst is remote — use plain `cp` for local copies")
	case dst.Remote:
		return directionUpload, nil
	default:
		return directionDownload, nil
	}
}

var cpCmd = &cobra.Command{
	Use:   "cp <src> <dst>",
	Short: "Copy a file or directory between the Mac and the sandbox",
	Long: `Copy a file or directory between the Mac and the sandbox VM, over ssh
to the running project. Direction is inferred from which arg wears the
colon:

  devm cp foo.txt :/etc/foo.conf              # host → guest
  devm cp ./src :/home/devm/src               # a directory, host → guest
  devm cp :/var/log/x.log ./x.log             # guest → host
  devm cp buzztrack:/root/dump.sql ./dump.sql # explicit project

":/path" alone infers the project of the current working directory;
"project:/path" is always explicit. The destination names the result:
` + "`devm cp ./src :/home/devm/src`" + ` makes /home/devm/src, never
/home/devm/src/src. A directory copied onto an existing directory merges
into it, in either direction, as tar does: what is there stays, and the
copy's files are added or replace their namesakes. Permission bits are
kept; setuid, setgid and sticky are not. A symlink named as the source
is followed; symlinks inside a directory stay links. "-" is stdin (as
src) or stdout (as dst), copied as raw bytes.

The project must be running, as for ` + "`devm shell`" + `. An upload whose
destination, or its directory, the devm user cannot write, and a
download of a source it cannot read, run with sudo.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		src, err := parseCpArg(args[0])
		if err != nil {
			return fmt.Errorf("src: %w", err)
		}
		dst, err := parseCpArg(args[1])
		if err != nil {
			return fmt.Errorf("dst: %w", err)
		}
		dir, err := resolveDirection(src, dst)
		if err != nil {
			return err
		}
		return runCp(cmd.Context(), cfg, dir, src, dst)
	},
}

// runCp attaches to the remote side's project and copies src to dst
// over ssh to it.
func runCp(ctx context.Context, ident identity.Config, dir direction, src, dst cpArg) error {
	remote := src
	if dir == directionUpload {
		remote = dst
	}
	project, err := cpProject(ctx, ident, remote.Project)
	if err != nil {
		return err
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("find ssh, which devm cp runs: %w", err)
	}
	target, err := attachProject(ident, project)
	if err != nil {
		// A refusal is the host's text alone.
		return err
	}
	ssh := cpSSH(func(script string) *exec.Cmd {
		argv := sshArgv(target.SSHConfigPath, target.HostAlias, stdinPipe, nil, script)
		return exec.CommandContext(ctx, sshPath, argv[1:]...)
	})
	if dir == directionUpload {
		return cpUpload(ssh, src.Path, path.Clean(dst.Path))
	}
	return cpDownload(ssh, path.Clean(src.Path), dst.Path)
}

// cpProject is the project the remote side names: "proj:" names it
// outright; ":" is the cwd's project, resolved through the daemon.
func cpProject(ctx context.Context, ident identity.Config, explicit string) (string, error) {
	if explicit != "" {
		if err := daemonInSync(ctx, ident); err != nil {
			return "", err
		}
		return explicit, nil
	}
	project, err := handshakeProject(ctx, ident)
	if errors.Is(err, config.ErrNoConfig) {
		return "", fmt.Errorf("%w (run `devm cp` from a project folder or use `project:/path` syntax)", err)
	}
	if err != nil {
		return "", err
	}
	return project.Name, nil
}

// cpSSH is ssh to the attached project, running a guest script.
type cpSSH func(script string) *exec.Cmd

// run runs script with stdin and stdout, keeping its stderr for the
// error.
func (ssh cpSSH) run(script string, stdin io.Reader, stdout io.Writer) error {
	cmd := ssh(script)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return sshFailure(err, stderr.String())
	}
	return nil
}

// cpUpload copies hostPath ("-": stdin, as raw bytes) to guestPath.
func cpUpload(ssh cpSSH, hostPath, guestPath string) error {
	if hostPath == "-" {
		return ssh.run(cpUploadScript(guestPath, true), os.Stdin, nil)
	}
	// The whole tree is checked before the guest is touched, so a file
	// cp cannot copy leaves nothing half-written there.
	entries, err := planCpTar(hostPath, path.Base(guestPath))
	if err != nil {
		return err
	}
	cmd := ssh(cpUploadScript(guestPath, false))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	writeErr := writeCpTar(stdin, entries)
	if err := stdin.Close(); writeErr == nil {
		writeErr = err
	}
	waitErr := cmd.Wait()
	// A guest that stops reading (its tar failed) breaks the pipe; its
	// stderr says why. Any other write failure is the Mac side's.
	if writeErr != nil && !errors.Is(writeErr, syscall.EPIPE) {
		return writeErr
	}
	if waitErr != nil {
		return sshFailure(waitErr, stderr.String())
	}
	return writeErr
}

// cpDownload copies guestPath to hostPath ("-": stdout, as raw bytes).
func cpDownload(ssh cpSSH, guestPath, hostPath string) error {
	if hostPath == "-" {
		return ssh.run(cpDownloadScript(guestPath, true), nil, os.Stdout)
	}
	cmd := ssh(cpDownloadScript(guestPath, false))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	extractErr := extractCpTar(stdout, hostPath)
	if errors.Is(extractErr, errCpEmptyStream) {
		// The guest sent nothing; its exit says why.
		if waitErr := cmd.Wait(); waitErr != nil {
			return sshFailure(waitErr, stderr.String())
		}
		return extractErr
	}
	if extractErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%w (the guest said: %s)", extractErr, msg)
		}
		return extractErr
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return sshFailure(waitErr, stderr.String())
	}
	return nil
}

// sshFailure is the error for an ssh that failed: what it (or the
// guest script) wrote to stderr, else how it exited.
func sshFailure(err error, stderr string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return errors.New(msg)
	}
	return fmt.Errorf("ssh: %w", err)
}

// cpUploadScript is the guest side of an upload to dst: it extracts a
// tar stream from stdin into dst's directory, keeping modes whatever
// the guest's umask (raw: writes stdin to dst). It runs as the devm
// user when that user can write the directory and dst, if dst exists;
// otherwise with sudo, so a root-owned dst is replaced as root.
func cpUploadScript(dst string, raw bool) string {
	dir, qdst := shellquote.Quote(path.Dir(dst)), shellquote.Quote(dst)
	write := "tar -x -p --no-same-owner -f - -C " + dir
	asRoot := "sudo -n " + write
	if raw {
		write = "cat > " + qdst
		asRoot = `sudo -n sh -c 'cat > "$1"' sh ` + qdst
	}
	return "if [ -d " + dir + " ] && [ -w " + dir + " ] && { [ -w " + qdst + " ] || ! { [ -e " + qdst + " ] || [ -L " + qdst + " ]; }; }; then exec " + write + "; fi\n" +
		cpSudoCheckDir(path.Dir(dst)) +
		"exec " + asRoot + "\n"
}

// cpDownloadScript is the guest side of a download of src: it writes
// src to stdout as a tar stream (raw: its bytes), as the devm user when
// it can read src and with sudo otherwise. A symlink src is followed,
// so the stream's root entry is named for what it points at; symlinks
// inside a directory stay links, and hard links arrive as regular
// files.
func cpDownloadScript(src string, raw bool) string {
	qsrc := shellquote.Quote(src)
	read := `sh -c 'r=$(readlink -f "$1") && exec tar -c --hard-dereference -f - -C "$(dirname "$r")" -- "$(basename "$r")"' sh ` + qsrc
	if raw {
		read = "cat " + qsrc
	}
	return "if [ -r " + qsrc + " ]; then exec " + read + "; fi\n" +
		cpSudoCheckDir(path.Dir(src)) +
		"exec sudo -n " + read + "\n"
}

// cpSudoCheckDir is the script lines that, as root (a directory the
// devm user cannot search is still checked), fail with cp's error when
// dir does not exist. sudo's own refusal stops the script first.
func cpSudoCheckDir(dir string) string {
	return "sudo -n true || exit 1\n" +
		"sudo -n test -d " + shellquote.Quote(dir) + " || { printf 'devm cp: %s: no such directory in the guest\\n' " + shellquote.Quote(dir) + " >&2; exit 1; }\n"
}

// cpTarEntry is one entry of an upload's tar stream: its header and the
// Mac path its content comes from.
type cpTarEntry struct {
	hostPath string
	hdr      *tar.Header
}

// planCpTar lists the tar entries for src, under the root entry name
// root: src itself (a symlink src is followed), then, for a directory,
// everything in it, symlinks as links. A file of any other type is an
// error naming it.
func planCpTar(src, root string) ([]cpTarEntry, error) {
	info, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	var entries []cpTarEntry
	var add func(p, name string, info fs.FileInfo) error
	add = func(p, name string, info fs.FileInfo) error {
		var link string
		switch mode := info.Mode(); {
		case mode.IsRegular(), mode.IsDir():
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			link = target
		default:
			return fmt.Errorf("%s is a %s; devm cp copies regular files, directories and symlinks", p, cpFileKind(mode))
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		// The guest's tar extracts as its own user (--no-same-owner);
		// the Mac's owner means nothing there.
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		// Only permission bits cross, as on download: setuid, setgid
		// and sticky do not.
		hdr.Mode &= int64(fs.ModePerm)
		hdr.Name = name
		if info.IsDir() {
			hdr.Name += "/"
		}
		entries = append(entries, cpTarEntry{hostPath: p, hdr: hdr})
		if !info.IsDir() {
			return nil
		}
		children, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		for _, c := range children {
			child := filepath.Join(p, c.Name())
			ci, err := os.Lstat(child)
			if err != nil {
				return err
			}
			if err := add(child, name+"/"+c.Name(), ci); err != nil {
				return err
			}
		}
		return nil
	}
	if err := add(src, root, info); err != nil {
		return nil, err
	}
	return entries, nil
}

// cpFileKind names a file type cp does not copy.
func cpFileKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeCharDevice != 0:
		return "character device"
	case mode&fs.ModeDevice != 0:
		return "block device"
	}
	return "special file (" + mode.String() + ")"
}

// writeCpTar writes entries to w as a tar stream.
func writeCpTar(w io.Writer, entries []cpTarEntry) error {
	tw := tar.NewWriter(w)
	for _, e := range entries {
		if err := tw.WriteHeader(e.hdr); err != nil {
			return fmt.Errorf("%s: %w", e.hostPath, err)
		}
		if e.hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := copyFileInto(tw, e.hostPath, e.hdr.Size); err != nil {
			return err
		}
	}
	return tw.Close()
}

// copyFileInto copies the size bytes p held when planned into w; a
// file that changed size since, grown or shrunk, fails.
func copyFileInto(w io.Writer, p string, size int64) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.CopyN(w, f, size); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	if n, _ := f.Read(make([]byte, 1)); n > 0 {
		return fmt.Errorf("%s: grew while being copied", p)
	}
	return nil
}

// errCpEmptyStream is a download whose guest side sent no tar stream.
var errCpEmptyStream = errors.New("the guest sent nothing to copy")

// extractCpTar extracts the tar stream r to dst: its first entry, the
// root, becomes dst (a directory root merges into an existing directory
// there), and every other entry must lie under the root. Its rule: dst
// must be a real directory, made or checked by this extraction, before
// anything below it is written, and every directory on the path to a
// write must be a real directory, not a symlink. An entry outside the
// root (by name, "..", or an absolute path) or breaking that rule is
// refused, as is any type other than a regular file, directory or
// symlink. Permission bits are kept.
func extractCpTar(r io.Reader, dst string) error {
	tr := tar.NewReader(r)
	type dirMode struct {
		path string
		perm fs.FileMode
	}
	var dirs []dirMode
	var root string
	// rootIsDir is whether dst is a real directory this extraction made
	// or checked; only then may an entry below the root be written.
	rootIsDir := false
	for first := true; ; first = false {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if first {
				return errCpEmptyStream
			}
			break
		}
		if err != nil {
			return fmt.Errorf("read the guest's tar stream: %w", err)
		}
		if first {
			root = strings.TrimSuffix(hdr.Name, "/")
			if root == "" || root == "." || root == ".." || strings.Contains(root, "/") {
				return fmt.Errorf("refusing tar entry %q: the stream's first entry must be one name", hdr.Name)
			}
		}
		rel, err := cpEntryPath(hdr.Name, root)
		if err != nil {
			return err
		}
		if first != (rel == "") {
			return fmt.Errorf("refusing tar entry %q: the stream must start with %s, once", hdr.Name, root)
		}
		target := dst
		if rel != "" {
			if !rootIsDir {
				return fmt.Errorf("refusing tar entry %q: %s is not a directory", hdr.Name, root)
			}
			target = filepath.Join(dst, filepath.FromSlash(rel))
			if err := noSymlinkBelow(dst, filepath.Dir(target)); err != nil {
				return fmt.Errorf("refusing tar entry %q: %w", hdr.Name, err)
			}
		}
		perm := fs.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(target, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			// Lstat: a symlink there is not a directory to write into
			// or chmod.
			if fi, err := os.Lstat(target); err != nil {
				return err
			} else if !fi.IsDir() {
				return fmt.Errorf("refusing tar entry %q: %s exists and is not a directory", hdr.Name, target)
			}
			dirs = append(dirs, dirMode{target, perm})
			if first {
				rootIsDir = true
			}
		case tar.TypeReg:
			if err := removeNonDir(target); err != nil {
				return err
			}
			if err := writeFileFrom(target, tr, perm); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := removeNonDir(target); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("refusing tar entry %q: type %q is not a regular file, directory or symlink", hdr.Name, hdr.Typeflag)
		}
	}
	// Last, deepest first, so a read-only directory is still written into.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := chmodDir(dirs[i].path, dirs[i].perm); err != nil {
			return err
		}
	}
	return nil
}

// chmodDir sets directory p's mode without following a symlink at p,
// which a later entry may have put where the directory was.
func chmodDir(p string, perm fs.FileMode) error {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(perm)
}

// cpEntryPath is name's path below root: "" for root itself. A name
// outside root, absolute, or not a clean path is refused.
func cpEntryPath(name, root string) (string, error) {
	name = strings.TrimSuffix(name, "/")
	if name == root {
		return "", nil
	}
	rel, ok := strings.CutPrefix(name, root+"/")
	if !ok || path.IsAbs(name) || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("refusing tar entry %q: it is outside %s", name, root)
	}
	return rel, nil
}

// noSymlinkBelow fails when any directory from dir up to, not
// including, top is a symlink, which an entry would be written through.
func noSymlinkBelow(top, dir string) error {
	for p := dir; p != top; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", p)
		}
	}
	return nil
}

// removeNonDir removes p unless it does not exist; a directory there is
// an error, since a file entry replaces a file but never a directory (a
// directory entry merges into one instead).
func removeNonDir(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory", p)
	}
	return os.Remove(p)
}

// writeFileFrom creates p, which must not exist, from r with mode perm.
func writeFileFrom(p string, r io.Reader, perm fs.FileMode) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func init() {
	rootCmd.AddCommand(cpCmd)
}
