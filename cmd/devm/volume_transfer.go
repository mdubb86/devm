package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/shellquote"
)

var (
	volumeImportReplace bool
	volumeImportYes     bool
)

var volumeImportCmd = &cobra.Command{
	Use:   "import <name> <folder|file.tar>",
	Short: "Fill a repo or volume from a Mac folder or a tar file",
	Long: `Copies a Mac folder or a tar file into the repo or volume called
name, over ssh to the running project. A folder's files arrive owned by
the devm user with their permission bits; symlinks stay links. A tar
file is extracted as it is, owners included, as ` + "`devm volume export`" + `
writes one; it is read whole first, and refused before anything changes
when it is not a tar or has a member that would be written outside the
volume: an absolute or ".." path, one through a symlink, or a hard
link to a file outside the archive. Symlinks may point anywhere.

The volume must be empty. --replace replaces what it holds, after
asking; --yes skips the question. The import is extracted beside the
volume's contents, in ` + importStage + `, and moved into place only once all of
it has arrived (the guest counts its bytes): an import cut short, by
Ctrl-C or a dropped connection, leaves the volume as it was. --replace
needs room in the volume for the old and the new data at once. A
folder or tar file with a top-level ` + importStage + ` or
` + importStageMarker + ` is refused.

A repo must hold a git checkout, or its next start refuses it: into a
repo, a folder must be the top of a git work tree with a commit checked
out, and a tar file must hold .git/HEAD at its top (a tar of a
checkout, as export writes one). Anything else is refused before
anything changes.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return runVolumeImport(cmd.Context(), cfg, args[0], args[1], volumeImportReplace, volumeImportYes, os.Stdout)
	},
}

var volumeExportCmd = &cobra.Command{
	Use:   "export <name> <file.tar>",
	Short: "Write a repo or volume to a tar file on the Mac",
	Long: `Writes everything in the repo or volume called name to a tar file,
owners and modes included, over ssh to the running project. A volume
mounted inside this one is not included: export it on its own. The file
is written whole or not at all; one already there is replaced.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return runVolumeExport(cmd.Context(), cfg, args[0], args[1])
	},
}

// runVolumeImport fills the cwd project's repo or volume called name
// from src, a folder or a tar file, emptying it first when replace,
// which asks unless yes.
func runVolumeImport(ctx context.Context, ident identity.Config, name, src string, replace, yes bool, out io.Writer) error {
	project, guestPath, repo, err := volumeTarget(ctx, ident, name, "import")
	if err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	var folder []cpTarEntry
	switch {
	case info.IsDir():
		if folder, err = planFolderTar(src); err != nil {
			return err
		}
		if repo {
			if err := requireFolderCheckout(name, src); err != nil {
				return err
			}
		}
	case info.Mode().IsRegular():
		members, err := checkTarFile(src)
		if err != nil {
			return err
		}
		if repo {
			if err := requireTarCheckout(name, src, members); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s is neither a folder nor a tar file", src)
	}
	if replace {
		ok, err := confirmDestructive(fmt.Sprintf("Replace everything in volume %s with %s?", name, src), yes)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "cancelled")
			return nil
		}
	}
	ssh, err := dialGuest(ctx, ident, project)
	if err != nil {
		return err
	}
	return importVolume(ssh, name, guestPath, src, folder, info.IsDir(), repo, replace)
}

// importVolume sends a folder's planned entries, or the tar file src
// as it is, into the volume name mounted at guestPath, telling the
// guest the stream's exact length so it can prove all of it arrived.
func importVolume(ssh guestSSH, name, guestPath, src string, folder []cpTarEntry, isFolder, repo, replace bool) error {
	if isFolder {
		size, err := cpTarSize(folder)
		if err != nil {
			return err
		}
		script := asGuestRoot(volumeImportScript(name, guestPath, true, repo, replace, size))
		return ssh.send(script, func(w io.Writer) error { return writeCpTar(w, folder) })
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	script := asGuestRoot(volumeImportScript(name, guestPath, false, repo, replace, info.Size()))
	return ssh.send(script, func(w io.Writer) error {
		n, err := io.Copy(w, f)
		if err == nil && n != info.Size() {
			err = fmt.Errorf("%s changed size while being sent (%d bytes, then %d)", src, info.Size(), n)
		}
		return err
	})
}

// cpTarSize is the length of the stream writeCpTar writes for entries:
// their headers, each regular file's planned size of data, padding and
// the end of the archive. A file that then differs from its plan fails
// writeCpTar.
func cpTarSize(entries []cpTarEntry) (int64, error) {
	var n countWriter
	tw := tar.NewWriter(&n)
	for _, e := range entries {
		if err := tw.WriteHeader(e.hdr); err != nil {
			return 0, fmt.Errorf("%s: %w", e.hostPath, err)
		}
		if e.hdr.Typeflag != tar.TypeReg {
			continue
		}
		if _, err := io.CopyN(tw, zeroReader{}, e.hdr.Size); err != nil {
			return 0, err
		}
	}
	if err := tw.Close(); err != nil {
		return 0, err
	}
	return int64(n), nil
}

// countWriter counts what is written to it.
type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

// zeroReader reads zeros forever.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// runVolumeExport writes the cwd project's repo or volume called name
// to file as a tar stream.
func runVolumeExport(ctx context.Context, ident identity.Config, name, file string) error {
	project, guestPath, _, err := volumeTarget(ctx, ident, name, "export")
	if err != nil {
		return err
	}
	// A signal cancels ctx, which kills ssh, so the export's temporary
	// file is removed rather than left behind.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ssh, err := dialGuest(ctx, ident, project)
	if err != nil {
		return err
	}
	return exportVolume(ctx, ssh, name, guestPath, file)
}

// exportVolume writes the volume name mounted at guestPath to file,
// through a temporary file beside it, renamed into place only once the
// guest's tar succeeded. A failure, or ctx ending, removes it.
func exportVolume(ctx context.Context, ssh guestSSH, name, guestPath, file string) error {
	f, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	runErr := ssh.run(asGuestRoot(volumeExportScript(name, guestPath)), nil, f)
	if err := f.Close(); runErr == nil {
		runErr = err
	}
	if runErr == nil && ctx.Err() != nil {
		runErr = ctx.Err()
	}
	if runErr == nil {
		runErr = os.Rename(tmp, file)
	}
	if runErr != nil {
		if ctx.Err() != nil {
			runErr = fmt.Errorf("export of %s interrupted", name)
		}
		if err := os.Remove(tmp); err != nil {
			return fmt.Errorf("%w (and removing %s: %v)", runErr, tmp, err)
		}
		return runErr
	}
	return nil
}

// volumeTarget is the cwd's project, where its repo or volume called
// name mounts in the guest, as the approved config declares it, and
// whether it is a repo. The project's VM must be running and name
// declared; verb names the command in the hint for a cwd outside a
// project.
func volumeTarget(ctx context.Context, ident identity.Config, name, verb string) (project, guestPath string, repo bool, err error) {
	if err := daemonInSync(ctx, ident); err != nil {
		return "", "", false, err
	}
	p, err := resolveProject(ident)
	if err != nil {
		return "", "", false, fmt.Errorf("%w (run `devm volume %s` from a project root)", err, verb)
	}
	c := client.New(ident)
	st, err := c.VMStatus(ctx, p.Name)
	if err != nil {
		return "", "", false, err
	}
	if !st.GetRunning() {
		return "", "", false, fmt.Errorf("project %s is not running; devm start first", p.Name)
	}
	volumes, err := c.VolumeList(ctx, p.Name, p.MacCwd, printWaiting)
	if err != nil {
		return "", "", false, err
	}
	for _, v := range volumes {
		if v.GetName() != name || v.GetOrphaned() {
			continue
		}
		if v.GuestPath == nil {
			return "", "", false, fmt.Errorf("the daemon reported no guest path for %s", name)
		}
		return p.Name, v.GetGuestPath(), v.GetKind() == hostv1.VolumeKind_VOLUME_KIND_REPO, nil
	}
	return "", "", false, fmt.Errorf("volume %s is not declared in devm.yaml", name)
}

// notACheckoutError is an import into a repo of a source that is not a
// git checkout: the repo's next start would refuse what it left.
func notACheckoutError(name, src, why string) error {
	return fmt.Errorf("repo %s must hold a git checkout, and %s %s: the next start would refuse the repo. "+
		"Import a full clone of the repo with a commit checked out, or a tar of one, as `devm volume export` writes", name, src, why)
}

// requireFolderCheckout refuses folder src for an import into repo name
// unless it is the top of a git work tree with a commit checked out, as
// the repo-clone stage requires of a repo's volume. git on the Mac says
// so.
func requireFolderCheckout(name, src string) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	// A worktree's or submodule's .git is a file naming a git directory
	// elsewhere on the Mac, which the import does not carry: git on the
	// Mac reads it, git in the guest cannot.
	dotGit := filepath.Join(real, ".git")
	if fi, err := os.Lstat(dotGit); err == nil && !fi.IsDir() {
		gitdir, err := os.ReadFile(dotGit)
		if err != nil {
			return err
		}
		return notACheckoutError(name, src, fmt.Sprintf("is a git worktree or submodule (its .git is a file, %q, pointing at a git directory the import does not carry)",
			strings.TrimSpace(string(gitdir))))
	}
	top, err := exec.Command("git", "-c", "core.fsmonitor=false", "-C", src, "rev-parse", "--show-toplevel").Output()
	if err != nil || strings.TrimSpace(string(top)) != real {
		return notACheckoutError(name, src, "is not the top of a git work tree")
	}
	if err := exec.Command("git", "-c", "core.fsmonitor=false", "-C", src, "rev-parse", "-q", "--verify", "HEAD^{commit}").Run(); err != nil {
		return notACheckoutError(name, src, "has no commit checked out")
	}
	return nil
}

// requireTarCheckout refuses a tar file for an import into repo name
// unless its members, as checkTarFile read them, hold .git/HEAD at the
// top: a tar of a checkout.
func requireTarCheckout(name, src string, members []string) error {
	for _, m := range members {
		if m == ".git/HEAD" {
			return nil
		}
	}
	return notACheckoutError(name, src, "has no .git/HEAD at its top, so it is not a tar of a git checkout")
}

// planFolderTar lists the tar entries for everything in the folder src,
// named relative to it ("./sub/file"); src itself has no entry, so the
// volume's own owner and mode stay. Symlinks are entries, never
// followed. src must be a folder, with no top-level importStage.
func planFolderTar(src string) ([]cpTarEntry, error) {
	entries, err := planCpTar(src, ".")
	if err != nil {
		return nil, err
	}
	for _, e := range entries[1:] {
		if usesImportStage(e.hdr.Name) {
			return nil, fmt.Errorf("%s holds %s, where devm stages an import; rename it first", src, filepath.Join(src, importStage))
		}
	}
	return entries[1:], nil
}

// checkTarFile reads the tar file src whole and refuses it when it is
// not a tar, or a member would write outside the directory it is
// extracted into: an absolute name, a ".." component, a path through a
// symlink an earlier member made (or a hard link to one), a hard link
// to anything outside the archive, or a member naming the directory
// itself that is not a directory. A symlink's own target is only data
// and may be anything. An empty archive passes. It returns every
// member's name, cleaned ("./a/" is "a").
func checkTarFile(src string) ([]string, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	symlinks := map[string]bool{}
	var members []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return members, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s is not a readable tar file: %w", src, err)
		}
		if err := checkTarMember(hdr, symlinks); err != nil {
			return nil, fmt.Errorf("%s: refusing member %q: %w", src, hdr.Name, err)
		}
		members = append(members, path.Clean(hdr.Name))
		// A hard link to a symlink is one too: writing through it
		// follows the same target.
		if hdr.Typeflag == tar.TypeSymlink || (hdr.Typeflag == tar.TypeLink && symlinks[path.Clean(hdr.Linkname)]) {
			symlinks[path.Clean(hdr.Name)] = true
		}
	}
}

// checkTarMember is why hdr would write outside the extraction
// directory, nil when it would not; symlinks are the paths earlier
// members made symlinks.
func checkTarMember(hdr *tar.Header, symlinks map[string]bool) error {
	if path.IsAbs(hdr.Name) {
		return errors.New("its name is absolute")
	}
	if escapes(hdr.Name) {
		return errors.New("its name has a \"..\" component")
	}
	if path.Clean(hdr.Name) == "." && hdr.Typeflag != tar.TypeDir {
		return errors.New("it names the volume itself but is not a directory")
	}
	if usesImportStage(hdr.Name) {
		return fmt.Errorf("devm stages an import in %s at the top of the volume", importStage)
	}
	if link := symlinkAbove(path.Clean(hdr.Name), symlinks); link != "" {
		return fmt.Errorf("its path goes through the symlink %s", link)
	}
	if hdr.Typeflag == tar.TypeLink {
		if path.IsAbs(hdr.Linkname) || escapes(hdr.Linkname) {
			return fmt.Errorf("it hard-links to %s, outside the archive", hdr.Linkname)
		}
		if link := symlinkAbove(path.Clean(hdr.Linkname), symlinks); link != "" {
			return fmt.Errorf("it hard-links to %s, through the symlink %s", hdr.Linkname, link)
		}
	}
	return nil
}

// symlinkAbove is the deepest directory above the cleaned relative path
// p that is in symlinks, "" when none is.
func symlinkAbove(p string, symlinks map[string]bool) string {
	for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
		if symlinks[dir] {
			return dir
		}
	}
	return ""
}

// escapes is whether the slash-separated path p has a ".." component;
// for a cleaned path, that is whether it climbs above where it starts.
func escapes(p string) bool {
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return true
		}
	}
	return false
}

// importStage is the directory, at the top of the volume, an import is
// extracted into before it replaces what the volume holds, and
// importStageMarker the file devm makes in it, so a later import knows
// a stage it finds is one devm left. An archive or folder with a
// top-level entry of either name is refused.
const (
	importStage       = ".devm-import"
	importStageMarker = ".devm-import-stage"
)

// usesImportStage is whether the slash-separated relative path p, as a
// tar member names it, is importStage or importStageMarker, or inside
// one.
func usesImportStage(p string) bool {
	first, _, _ := strings.Cut(path.Clean(p), "/")
	return first == importStage || first == importStageMarker
}

// volumeImportScript is the guest side of an import into the volume
// name mounted at guestPath, a bash script to run as root
// (asGuestRoot). It refuses a path with no volume mounted, a volume
// with another mounted inside it, an importStage devm did not make, and
// a volume holding anything unless replace. It extracts the tar stream
// on stdin into importStage, on the volume's own filesystem, counting
// the bytes it reads: tar alone takes a stream cut at a member boundary
// for a whole one. Only when exactly size bytes arrived does it empty
// the volume (replace) and move the import into place, so a stream cut
// short, by Ctrl-C or a dropped ssh, leaves the volume as it was. A
// stage is removed on a failure before the swap, and one devm left is
// removed first; a step of the swap that fails stops it, says so and
// keeps the stage, which then holds the import. A folder's contents,
// and a repo's, are handed to the devm user, the mount root and symlink
// targets left alone; a tar file's otherwise keep their owners, and its
// "." entry sets the mount root's. Nothing it checks, empties or chowns
// crosses into a volume mounted inside this one.
func volumeImportScript(name, guestPath string, folder, repo, replace bool, size int64) string {
	p, n := shellquote.Quote(guestPath), shellquote.Quote(name)
	s := shellquote.Quote(guestPath + "/" + importStage)
	marker := shellquote.Quote(guestPath + "/" + importStage + "/" + importStageMarker)
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	writeVolumeMountedCheck(&b, n, p)
	// Another volume mounted below this one would be emptied or filled
	// along with it, or hide what was extracted under its mount point.
	fmt.Fprintf(&b, "targets=$(findmnt -R -l -n -o TARGET %s)\n", p)
	b.WriteString("others=\n")
	b.WriteString("while IFS= read -r t; do\n")
	fmt.Fprintf(&b, "  if [ \"$t\" != %s ]; then others=\"$others${others:+, }$t\"; fi\n", p)
	b.WriteString("done <<< \"$targets\"\n")
	b.WriteString("if [ -n \"$others\" ]; then\n")
	fmt.Fprintf(&b, "  printf 'volume %%s has other volumes mounted inside it (%%s); devm volume import can'\\''t fill it\\n' %s \"$others\" >&2\n", n)
	b.WriteString("  exit 1\nfi\n")
	// Only a stage devm made, with its marker, is removed.
	fmt.Fprintf(&b, "if [ -e %s ] || [ -L %s ]; then\n", s, s)
	fmt.Fprintf(&b, "  if [ -d %s ] && [ ! -L %s ] && [ -f %s ]; then\n", s, s, marker)
	fmt.Fprintf(&b, "    find %s -xdev -delete\n", s)
	b.WriteString("  else\n")
	fmt.Fprintf(&b, "    printf 'volume %%s holds %%s, which devm did not make; move it out of the way, then import again\\n' %s %s >&2\n", n, s)
	b.WriteString("    exit 1\n  fi\nfi\n")
	if !replace {
		fmt.Fprintf(&b, "entries=$(find %s -xdev -mindepth 1 -maxdepth 1 -print -quit)\n", p)
		b.WriteString("if [ -n \"$entries\" ]; then\n")
		fmt.Fprintf(&b, "  printf 'volume %%s already holds data; pass --replace to empty it first\\n' %s >&2\n", n)
		b.WriteString("  exit 1\nfi\n")
	}
	// The stream is counted by wc -c reading a copy of it through a FIFO:
	// a bare number, never a tool's localized message.
	b.WriteString("count=$(mktemp)\n")
	b.WriteString("fifo=$(mktemp -u)\n")
	fmt.Fprintf(&b, "unstage() { rm -f \"$count\" \"$fifo\"; if [ -e %s ]; then find %s -xdev -delete; fi; }\n", s, s)
	b.WriteString("trap unstage EXIT\n")
	b.WriteString("mkfifo \"$fifo\"\n")
	fmt.Fprintf(&b, "mkdir %s\n", s)
	fmt.Fprintf(&b, ": > %s\n", marker)
	extract := fmt.Sprintf("tar -x -f - -C %s --no-same-owner", s)
	if !folder {
		// The stage starts as the mount root is, so an archive with no
		// "." entry leaves the root's owner and mode as they were.
		fmt.Fprintf(&b, "chown --reference=%s %s\n", p, s)
		fmt.Fprintf(&b, "chmod --reference=%s %s\n", p, s)
		extract = fmt.Sprintf("tar -x -f - -C %s --same-owner --numeric-owner", s)
	}
	// The counter starts right before tee, its only writer: a step that
	// failed in between would leave it waiting on the FIFO for good,
	// holding the session's output open, and the import would hang.
	b.WriteString("LC_ALL=C wc -c < \"$fifo\" > \"$count\" &\n")
	b.WriteString("counter=$!\n")
	fmt.Fprintf(&b, "tee \"$fifo\" | %s\n", extract)
	b.WriteString("wait \"$counter\"\n")
	b.WriteString("got=$(tr -d ' \\t\\n' < \"$count\")\n")
	fmt.Fprintf(&b, "if [ \"$got\" != %d ]; then\n", size)
	fmt.Fprintf(&b, "  printf 'volume %%s: the import stream ended after %%s of %%s bytes; the volume is unchanged\\n' %s \"${got:-?}\" %d >&2\n", n, size)
	b.WriteString("  exit 1\nfi\n")
	if folder || repo {
		fmt.Fprintf(&b, "find %s -xdev -mindepth 1 -exec chown -h devm:devm {} +\n", s)
	}
	// From here a failed step keeps the stage: it holds the whole import.
	b.WriteString("trap 'rm -f \"$count\" \"$fifo\"' EXIT\n")
	b.WriteString("shopt -s dotglob nullglob\n")
	if replace {
		fmt.Fprintf(&b, "for e in %s/*; do\n", p)
		fmt.Fprintf(&b, "  [ \"$e\" = %s ] && continue\n", s)
		b.WriteString("  if ! find \"$e\" -xdev -delete; then\n")
		fmt.Fprintf(&b, "    printf 'volume %%s: could not delete %%s; part of the old content is gone, and the whole import is in %%s\\n' %s \"$e\" %s >&2\n", n, s)
		b.WriteString("    exit 1\n  fi\ndone\n")
	}
	fmt.Fprintf(&b, "for e in %s/*; do\n", s)
	fmt.Fprintf(&b, "  [ \"$e\" = %s ] && continue\n", marker)
	fmt.Fprintf(&b, "  if ! mv -- \"$e\" %s/; then\n", p)
	fmt.Fprintf(&b, "    printf 'volume %%s: could not move %%s into place; the rest of the import is in %%s\\n' %s \"$e\" %s >&2\n", n, s)
	b.WriteString("    exit 1\n  fi\ndone\n")
	switch {
	case repo:
		// git checks the owner of a work tree's top, here the mount root:
		// a repo's root is the devm user's whatever the tar's "." says
		// (an exception to leaving the root alone, for repos only).
		if !folder {
			fmt.Fprintf(&b, "chmod --reference=%s %s\n", s, p)
		}
		fmt.Fprintf(&b, "chown -h devm:devm %s\n", p)
	case !folder:
		fmt.Fprintf(&b, "chown --reference=%s %s\n", s, p)
		fmt.Fprintf(&b, "chmod --reference=%s %s\n", s, p)
	}
	fmt.Fprintf(&b, "rm %s\n", marker)
	fmt.Fprintf(&b, "rmdir %s\n", s)
	return b.String()
}

// volumeExportScript is the guest side of an export of the volume name
// mounted at guestPath, a bash script to run as root (asGuestRoot):
// everything in it as a tar stream on stdout, with numeric owners,
// leaving out any volume mounted inside it.
func volumeExportScript(name, guestPath string) string {
	p, n := shellquote.Quote(guestPath), shellquote.Quote(name)
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	writeVolumeMountedCheck(&b, n, p)
	fmt.Fprintf(&b, "tar -c -f - -C %s --numeric-owner --one-file-system .\n", p)
	return b.String()
}

// writeVolumeMountedCheck writes the script lines that fail when no
// filesystem is mounted at p: a name declared but not yet attached
// (approved, awaiting a restart) would otherwise read or write the
// guest's root disk.
func writeVolumeMountedCheck(b *strings.Builder, n, p string) {
	fmt.Fprintf(b, "if ! mountpoint -q %s; then\n", p)
	fmt.Fprintf(b, "  printf 'volume %%s: nothing is mounted at %%s; restart the project (devm stop, devm start) to attach it\\n' %s %s >&2\n", n, p)
	b.WriteString("  exit 1\nfi\n")
}

// asGuestRoot is the ssh command that runs script with bash as root.
func asGuestRoot(script string) string {
	return "sudo -n bash -c " + shellquote.Quote(script)
}
