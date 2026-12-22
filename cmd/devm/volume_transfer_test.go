package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/shellquote"
)

// volumeGuest is a guestSSH that runs each script under a local sh
// standing in for the guest, with shims first on PATH: sudo runs its
// command; mountpoint exits mountpointRC; findmnt lists the path it is
// given, then nested, one a line; chown and tar log each call (tar then
// runs macOS tar, extracting with -p, as the guest's GNU tar does run as
// root); chmod takes GNU's --reference=FILE.
type volumeGuest struct {
	ssh              guestSSH
	chownLog, tarLog string
}

func newVolumeGuest(t *testing.T, mountpointRC int, nested ...string) volumeGuest {
	t.Helper()
	bin := t.TempDir()
	g := volumeGuest{chownLog: filepath.Join(bin, "chown.log"), tarLog: filepath.Join(bin, "tar.log")}
	var listNested strings.Builder
	for _, n := range nested {
		fmt.Fprintf(&listNested, "printf '%%s\\n' %s\n", shellquote.Quote(n))
	}
	shims := map[string]string{
		"sudo":       "#!/bin/sh\n[ \"$1\" = -n ] && shift\nexec \"$@\"\n",
		"mountpoint": "#!/bin/sh\nexit " + string(rune('0'+mountpointRC)) + "\n",
		"findmnt":    "#!/bin/sh\nfor a do last=$a; done\nprintf '%s\\n' \"$last\"\n" + listNested.String(),
		"chown":      "#!/bin/sh\necho \"$*\" >> \"$CHOWN_LOG\"\n",
		"tar": "#!/bin/sh\necho \"$*\" >> \"$TAR_LOG\"\n" +
			"if [ \"$1\" = -x ]; then shift; exec /usr/bin/tar -x -p \"$@\"; fi\nexec /usr/bin/tar \"$@\"\n",
		"chmod": "#!/bin/sh\ncase \"$1\" in --reference=*) ref=${1#--reference=}; shift; " +
			"mode=$(/usr/bin/stat -c %a \"$ref\" 2>/dev/null || /usr/bin/stat -f %Lp \"$ref\"); exec /bin/chmod \"$mode\" \"$@\";; esac\n" +
			"exec /bin/chmod \"$@\"\n",
	}
	for name, body := range shims {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
	}
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CHOWN_LOG="+g.chownLog, "TAR_LOG="+g.tarLog, "COPYFILE_DISABLE=1")
	g.ssh = func(script string) *exec.Cmd {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = env
		return cmd
	}
	return g
}

// folderOf is a Mac folder holding files, name → content, each 0644.
func folderOf(t *testing.T, files map[string]string) string {
	t.Helper()
	d := t.TempDir()
	for name, content := range files {
		p := filepath.Join(d, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		writeFileMode(t, p, content, 0o644)
	}
	return d
}

// treeOf is every path below dir, relative, sorted.
func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out = append(out, rel)
		return err
	}))
	sort.Strings(out)
	return out
}

func importFolder(t *testing.T, g volumeGuest, vol, src string, replace bool) error {
	t.Helper()
	entries, err := planFolderTar(src)
	require.NoError(t, err)
	return importVolume(g.ssh, "data", vol, src, entries, true, false, replace)
}

// A volume that holds anything is refused, and nothing is extracted.
func TestVolumeImport_RefusesANonEmptyVolume(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := folderOf(t, map[string]string{".hidden": "old"})

	err := importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), false)

	require.Error(t, err)
	assert.Equal(t, "volume data already holds data; pass --replace to empty it first", err.Error())
	assert.Equal(t, []string{".hidden"}, treeOf(t, vol))
	assert.Empty(t, readLog(t, g.tarLog))
}

// --replace replaces what the volume holds: what was there is gone, a
// namesake and dotfiles included, the import's files are in place, and
// no stage is left.
func TestVolumeImport_ReplaceSwapsInTheImport(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := folderOf(t, map[string]string{"old": "o", "sub/deep": "d", "same": "before", ".dot": "x"})

	require.NoError(t, importFolder(t, g, vol, folderOf(t, map[string]string{"same": "after", "new": "n", ".newdot": "y"}), true))

	assert.Equal(t, []string{".newdot", "new", "same"}, treeOf(t, vol))
	got, err := os.ReadFile(filepath.Join(vol, "same"))
	require.NoError(t, err)
	assert.Equal(t, "after", string(got))
}

// cutTar is a tar file of three 4 KiB members, as Go writes one, cut
// after cut bytes: mid-member, or at a member boundary, which tar
// itself (GNU's and macOS's) takes for a whole archive and exits 0 on.
func cutTar(t *testing.T, cut int) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range []string{"./first", "./second", "./third"} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 4096, Uid: os.Getuid(), Gid: os.Getgid()}))
		_, err := tw.Write(make([]byte, 4096))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	file := filepath.Join(t.TempDir(), "cut.tar")
	require.NoError(t, os.WriteFile(file, buf.Bytes()[:cut], 0o644))
	return file
}

// cutStreamGuest is g with a stream that stops after cut bytes, as a
// Ctrl-C or a dropped ssh leaves it: the script sees EOF on stdin.
func cutStreamGuest(g volumeGuest, cut int64) guestSSH {
	return func(script string) *exec.Cmd {
		cmd := g.ssh(script)
		cmd.Args[len(cmd.Args)-1] = "head -c " + fmt.Sprint(cut) + " | { " + script + "\n}"
		return cmd
	}
}

// A stream cut short fails the import and leaves the volume as it was,
// with --replace its old content all there, and no stage left. A cut at
// a member boundary is the case tar itself misses: it exits 0 with two
// of the three files; the byte count catches it.
func TestVolumeImport_AStreamCutShortChangesNothing(t *testing.T) {
	const member = 512 + 4096
	for _, cut := range []int{member + 612, 2 * member} {
		for _, replace := range []bool{true, false} {
			t.Run(fmt.Sprintf("cut=%d/replace=%v", cut, replace), func(t *testing.T) {
				g := newVolumeGuest(t, 0)
				vol := t.TempDir()
				if replace {
					vol = folderOf(t, map[string]string{"old": "o", "sub/deep": "d"})
				}
				before := treeOf(t, vol)
				whole := cutTar(t, 3*member+1024)
				full, err := os.Stat(whole)
				require.NoError(t, err)

				err = importVolume(cutStreamGuest(g, int64(cut)), "data", vol, whole, nil, false, false, replace)

				require.Error(t, err)
				if cut == 2*member {
					assert.Equal(t, fmt.Sprintf("volume data: the import stream ended after %d of %d bytes; the volume is unchanged", cut, full.Size()), err.Error())
				}
				assert.Equal(t, before, treeOf(t, vol))
			})
		}
	}
}

// A step that fails before the stream is read fails the import; it
// does not leave the import hanging on a counter with no writer.
func TestVolumeImport_AFailedSetupStepFailsWithoutHanging(t *testing.T) {
	g := newVolumeGuest(t, 0)
	bin := filepath.Dir(g.chownLog)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "chmod"), []byte("#!/bin/sh\necho 'chmod: refused' >&2\nexit 1\n"), 0o755))
	vol, archive := t.TempDir(), cutTar(t, 3*(512+4096)+1024)

	done := make(chan error, 1)
	go func() { done <- importVolume(g.ssh, "data", vol, archive, nil, false, false, false) }()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chmod: refused")
	case <-time.After(30 * time.Second):
		t.Fatal("the import hung after a failed chmod")
	}
	assert.Empty(t, treeOf(t, vol))
}

// The length the Mac announces for a folder is exactly what it sends.
// The guest counts the stream as a bare number, not from a tool's
// message: under a German locale, with a dd that speaks German on PATH
// (as GNU dd does, translated), a whole import still counts whole.
func TestVolumeImport_TheCountIgnoresTheLocale(t *testing.T) {
	g := newVolumeGuest(t, 0)
	bin := filepath.Dir(g.chownLog)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "dd"), []byte("#!/bin/sh\nn=$(cat | wc -c)\necho \"$n Bytes (1,0 kB) kopiert\" >&2\n"), 0o755))
	german := func(script string) *exec.Cmd {
		cmd := g.ssh(script)
		cmd.Env = append(cmd.Env, "LC_ALL=de_DE.UTF-8", "LANG=de_DE.UTF-8")
		return cmd
	}
	vol := t.TempDir()

	require.NoError(t, importVolume(german, "data", vol, cutTar(t, 3*(512+4096)+1024), nil, false, false, false))

	assert.Equal(t, []string{"first", "second", "third"}, treeOf(t, vol))
	script := volumeImportScript("data", "/v", false, false, false, 1)
	assert.Contains(t, script, `LC_ALL=C wc -c < "$fifo" > "$count" &`)
	assert.NotContains(t, script, "dd ")
}

func TestCpTarSize(t *testing.T) {
	src := folderOf(t, map[string]string{"a": "x", "dir/b": strings.Repeat("y", 1000), "long/" + strings.Repeat("n", 150): "z"})
	entries, err := planFolderTar(src)
	require.NoError(t, err)
	size, err := cpTarSize(entries)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, writeCpTar(&buf, entries))
	assert.Equal(t, int64(buf.Len()), size)
}

// A stage an earlier, killed import left, with devm's marker, is
// removed before the next one: it neither counts as data nor survives.
func TestVolumeImport_ALeftoverStageIsRemoved(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := folderOf(t, map[string]string{importStage + "/half": "h", importStage + "/" + importStageMarker: ""})

	require.NoError(t, importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), false))

	assert.Equal(t, []string{"new"}, treeOf(t, vol))
}

// A .devm-import devm did not make, with no marker, is the guest's: an
// import, --replace or not, refuses and leaves it.
func TestVolumeImport_RefusesAStageDevmDidNotMake(t *testing.T) {
	for _, replace := range []bool{false, true} {
		g := newVolumeGuest(t, 0)
		vol := folderOf(t, map[string]string{importStage + "/mine": "m"})

		err := importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), replace)

		require.Error(t, err)
		assert.Equal(t, "volume data holds "+vol+"/"+importStage+", which devm did not make; move it out of the way, then import again", err.Error())
		assert.Equal(t, []string{importStage, importStage + "/mine"}, treeOf(t, vol))
	}
}

// A step of the swap that fails stops it there, says which, and keeps
// the stage, which holds the import: nothing after the failure runs.
func TestVolumeImport_AFailedSwapStepStopsLoudly(t *testing.T) {
	for _, tc := range []struct {
		tool, want string
	}{
		{"find", "could not delete"},
		{"mv", "could not move"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			g := newVolumeGuest(t, 0)
			bin := filepath.Dir(g.chownLog)
			failing := "#!/bin/sh\nfor a do case \"$a\" in *-delete) [ \"$1\" != \"${1%.devm-import}\" ] || exit 1;; esac; done\nexec /usr/bin/find \"$@\"\n"
			if tc.tool == "mv" {
				failing = "#!/bin/sh\nexit 1\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(bin, tc.tool), []byte(failing), 0o755))
			vol := folderOf(t, map[string]string{"old": "o"})

			err := importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), true)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "volume data: "+tc.want)
			assert.Contains(t, err.Error(), "the "+map[string]string{"find": "whole import", "mv": "rest of the import"}[tc.tool]+" is in "+vol+"/"+importStage)
			assert.Contains(t, treeOf(t, vol), importStage+"/new", "the stage keeps the import")
		})
	}
}

// A folder imports into an empty volume, extracted into the stage
// without the stream's owners; then its contents, never the mount root,
// are handed to devm, a symlink itself rather than what it points at.
func TestVolumeImport_FolderIsOwnedByDevm(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := t.TempDir()
	src := folderOf(t, map[string]string{"a/b": "x"})
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(src, "link")))

	require.NoError(t, importFolder(t, g, vol, src, false))

	stage := vol + "/" + importStage
	assert.Equal(t, []string{"a", "a/b", "link"}, treeOf(t, vol))
	assert.Equal(t, "-x -f - -C "+stage+" --no-same-owner\n", readLog(t, g.tarLog))
	chown := strings.Fields(readLog(t, g.chownLog))
	require.GreaterOrEqual(t, len(chown), 2, chown)
	assert.Equal(t, []string{"-h", "devm:devm"}, chown[:2])
	assert.ElementsMatch(t, []string{stage + "/" + importStageMarker, stage + "/a", stage + "/a/b", stage + "/link"}, chown[2:])
}

// A volume with others mounted inside it is refused before anything is
// probed, emptied or extracted: with --replace its files stay.
func TestVolumeImport_RefusesAVolumeWithOthersMountedInside(t *testing.T) {
	vol := folderOf(t, map[string]string{"keep": "k"})
	g := newVolumeGuest(t, 0, vol+"/a", vol+"/b/c")

	err := importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), true)

	require.Error(t, err)
	assert.Equal(t, "volume data has other volumes mounted inside it ("+vol+"/a, "+vol+"/b/c); devm volume import can't fill it", err.Error())
	assert.Equal(t, []string{"keep"}, treeOf(t, vol))
	assert.Empty(t, readLog(t, g.tarLog))

	script := volumeImportScript("data", "/v", false, false, true, 1024)
	nestedCheck := strings.Index(script, "findmnt -R -l -n -o TARGET '/v'")
	require.GreaterOrEqual(t, nestedCheck, 0, script)
	assert.Less(t, nestedCheck, strings.Index(script, "-delete"), "the nested-mount check must come before the delete")
}

// Nothing the import script or the export script does crosses into a
// volume mounted inside this one, and the chown never follows a
// symlink.
func TestVolumeScripts_StayOnTheVolumesFilesystem(t *testing.T) {
	const p = "/home/devm/v"
	for _, tc := range []struct {
		script string
		want   []string
	}{
		{volumeImportScript("v", p, true, false, false, 1024), []string{
			"find '/home/devm/v/.devm-import' -xdev -delete",
			"entries=$(find '/home/devm/v' -xdev -mindepth 1 -maxdepth 1 -print -quit)\n",
			"find '/home/devm/v/.devm-import' -xdev -mindepth 1 -exec chown -h devm:devm {} +\n",
		}},
		{volumeImportScript("v", p, false, false, true, 1024), []string{
			"find '/home/devm/v/.devm-import' -xdev -delete",
			"  if ! find \"$e\" -xdev -delete; then\n",
		}},
		{volumeExportScript("v", p), []string{"tar -c -f - -C '/home/devm/v' --numeric-owner --one-file-system .\n"}},
	} {
		for _, w := range tc.want {
			assert.Contains(t, tc.script, w)
		}
		assert.NotContains(t, tc.script, "chown -R")
	}
}

// A tar file's "." entry sets the mount root's mode, as export wrote
// it; one with no "." entry leaves the root as it was.
func TestVolumeImport_TarFileDotEntrySetsTheRoot(t *testing.T) {
	write := func(t *testing.T, hdrs ...*tar.Header) string {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, h := range hdrs {
			require.NoError(t, tw.WriteHeader(h))
		}
		require.NoError(t, tw.Close())
		p := filepath.Join(t.TempDir(), "v.tar")
		require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o644))
		return p
	}
	g := newVolumeGuest(t, 0)
	own := func(h *tar.Header) *tar.Header { h.Uid, h.Gid = os.Getuid(), os.Getgid(); return h }

	vol := t.TempDir()
	require.NoError(t, os.Chmod(vol, 0o755))
	require.NoError(t, importVolume(g.ssh, "data", vol, write(t, own(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o700})), nil, false, false, false))
	assert.Equal(t, os.FileMode(0o700), fileMode(t, vol))

	vol = t.TempDir()
	require.NoError(t, os.Chmod(vol, 0o751))
	require.NoError(t, importVolume(g.ssh, "data", vol, write(t, own(&tar.Header{Name: "./d/", Typeflag: tar.TypeDir, Mode: 0o755})), nil, false, false, false))
	assert.Equal(t, os.FileMode(0o751), fileMode(t, vol))
	assert.Equal(t, []string{"d"}, treeOf(t, vol))
}

// A tar file is extracted as it is, its owners kept, and not chowned:
// only the stage and the mount root take each other's owner.
func TestVolumeImport_TarFileKeepsItsOwners(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := t.TempDir()
	file := filepath.Join(t.TempDir(), "v.tar")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./f", Typeflag: tar.TypeReg, Mode: 0o600, Size: 2, Uid: os.Getuid(), Gid: os.Getgid()}))
	_, err := tw.Write([]byte("hi"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, os.WriteFile(file, buf.Bytes(), 0o644))

	require.NoError(t, importVolume(g.ssh, "data", vol, file, nil, false, false, false))

	got, err := os.ReadFile(filepath.Join(vol, "f"))
	require.NoError(t, err)
	assert.Equal(t, "hi", string(got))
	assert.Equal(t, os.FileMode(0o600), fileMode(t, filepath.Join(vol, "f")))
	stage := vol + "/" + importStage
	assert.Equal(t, "-x -f - -C "+stage+" --same-owner --numeric-owner\n", readLog(t, g.tarLog))
	assert.Equal(t, "--reference="+vol+" "+stage+"\n--reference="+stage+" "+vol+"\n", readLog(t, g.chownLog))
}

// A source with a top-level .devm-import, where the guest stages the
// import, is refused on the Mac, before anything reaches the guest.
func TestVolumeImport_RefusesTheStageName(t *testing.T) {
	_, err := planFolderTar(folderOf(t, map[string]string{importStage + "/x": "x"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "where devm stages an import; rename it first")

	_, err = planFolderTar(folderOf(t, map[string]string{"sub/" + importStage + "/x": "x"}))
	require.NoError(t, err, "only the top level is the stage")

	for _, name := range []string{"./" + importStage + "/", importStage + "/f", "./" + importStage} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}))
		require.NoError(t, tw.Close())
		p := filepath.Join(t.TempDir(), "v.tar")
		require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o644))
		_, err := checkTarFile(p)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "devm stages an import in .devm-import at the top of the volume", name)
	}
}

// A path with nothing mounted (declared, not yet attached) is refused
// by import and export alike, before anything is read or written.
func TestVolumeScripts_RefuseAPathWithNothingMounted(t *testing.T) {
	g := newVolumeGuest(t, 1)
	vol := t.TempDir()
	want := "volume data: nothing is mounted at " + vol + "; restart the project (devm stop, devm start) to attach it"

	err := importFolder(t, g, vol, folderOf(t, map[string]string{"new": "n"}), true)
	require.Error(t, err)
	assert.Equal(t, want, err.Error())

	dir := t.TempDir()
	err = exportVolume(context.Background(), g.ssh, "data", vol, filepath.Join(dir, "v.tar"))
	require.Error(t, err)
	assert.Equal(t, want, err.Error())
	assert.Empty(t, treeOf(t, dir))
	assert.Empty(t, readLog(t, g.tarLog))
}

// The guest path is quoted: a space and a quote in it reach the guest's
// commands as one argument.
func TestVolumeScripts_QuoteThePath(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := filepath.Join(t.TempDir(), "it's a vol")
	require.NoError(t, os.Mkdir(vol, 0o755))

	require.NoError(t, importFolder(t, g, vol, folderOf(t, map[string]string{"f": "x"}), false))
	assert.Equal(t, []string{"f"}, treeOf(t, vol))
}

// Export writes the volume's tar stream to the file, through a
// temporary file beside it, which is gone afterwards; a failure leaves
// an existing file as it was and no temporary file.
func TestVolumeExport_WritesThroughATmpFile(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := folderOf(t, map[string]string{"f": "x"})
	dir := t.TempDir()
	out := filepath.Join(dir, "v.tar")

	require.NoError(t, exportVolume(context.Background(), g.ssh, "data", vol, out))

	assert.Equal(t, []string{"v.tar"}, treeOf(t, dir))
	assert.Equal(t, "-c -f - -C "+vol+" --numeric-owner --one-file-system .\n", readLog(t, g.tarLog))
	f, err := os.Open(out)
	require.NoError(t, err)
	defer f.Close()
	var names []string
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	assert.Equal(t, []string{"./", "./f"}, names)

	err = exportVolume(context.Background(), fakeSSH("printf partial; echo 'tar: boom' >&2; exit 2"), "data", vol, out)
	require.Error(t, err)
	assert.Equal(t, "tar: boom", err.Error())
	assert.Equal(t, []string{"v.tar"}, treeOf(t, dir))
	after, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.NotEqual(t, "partial", string(after))
}

// An export interrupted mid-stream (a signal cancels its context, which
// kills ssh) removes its temporary file and writes nothing.
func TestVolumeExport_InterruptRemovesTheTmpFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(t.TempDir(), "streaming")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ssh := guestSSH(func(string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "printf partial; echo > '"+fifo+"'; exec sleep 30")
	})
	go func() {
		// Opening the fifo returns once the guest has written part of
		// the stream: the user presses Ctrl-C then.
		if f, err := os.Open(fifo); err == nil {
			_, _ = io.ReadAll(f)
			f.Close()
		}
		cancel()
	}()

	err := exportVolume(ctx, ssh, "data", "/x", filepath.Join(dir, "v.tar"))

	require.Error(t, err)
	assert.Equal(t, "export of data interrupted", err.Error())
	assert.Empty(t, treeOf(t, dir))
}

// A tar source is read whole and refused before anything reaches the
// guest when it is not a tar or a member would be written outside the
// volume; a symlink may point anywhere, but nothing is written through
// one.
func TestCheckTarFile(t *testing.T) {
	write := func(t *testing.T, hdrs ...*tar.Header) string {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, h := range hdrs {
			require.NoError(t, tw.WriteHeader(h))
		}
		require.NoError(t, tw.Close())
		p := filepath.Join(t.TempDir(), "v.tar")
		require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o644))
		return p
	}
	dir := func(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755} }
	sym := func(name, target string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target}
	}
	hard := func(name, target string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target}
	}

	require.NoError(t, tarCheckErr(checkTarFile(write(t))), "an empty archive")
	require.NoError(t, tarCheckErr(checkTarFile(write(t, dir("./"), dir("./sub/"), sym("./sub/in", "../f"), hard("./h", "./sub/f")))))
	require.NoError(t, tarCheckErr(checkTarFile(write(t, dir("./bin/"), sym("./bin/python", "/usr/bin/python3"), sym("./up", "../../x")))),
		"a symlink's target is only data")

	notTar := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(notTar, bytes.Repeat([]byte("not a tar file\n"), 100), 0o644))
	_, err := checkTarFile(notTar)
	require.Error(t, err)
	assert.Contains(t, err.Error(), notTar+" is not a readable tar file")

	for _, tc := range []struct {
		hdrs []*tar.Header
		want string
	}{
		{[]*tar.Header{dir("/etc/")}, `refusing member "/etc/": its name is absolute`},
		{[]*tar.Header{dir("./a/../../b/")}, `refusing member "./a/../../b/": its name has a ".." component`},
		{[]*tar.Header{sym("./l", "/etc"), dir("./l/x/"), hard("./l/x/passwd", "./f")}, `refusing member "./l/x/": its path goes through the symlink l`},
		{[]*tar.Header{sym("l", "/etc"), {Name: "l/passwd", Typeflag: tar.TypeReg}}, `refusing member "l/passwd": its path goes through the symlink l`},
		{[]*tar.Header{dir("./d/"), sym("./d/l", "/etc"), hard("./d/l/a/b", "./f")}, `refusing member "./d/l/a/b": its path goes through the symlink d/l`},
		{[]*tar.Header{hard("./h", "/etc/shadow")}, `refusing member "./h": it hard-links to /etc/shadow, outside the archive`},
		{[]*tar.Header{hard("./h", "../x")}, `refusing member "./h": it hard-links to ../x, outside the archive`},
		{[]*tar.Header{sym("./l", "/etc"), hard("./h", "./l/shadow")}, `refusing member "./h": it hard-links to ./l/shadow, through the symlink l`},
		{[]*tar.Header{sym("./l", "/etc"), hard("./h", "./l"), {Name: "./h/passwd", Typeflag: tar.TypeReg}}, `refusing member "./h/passwd": its path goes through the symlink h`},
		{[]*tar.Header{{Name: ".", Typeflag: tar.TypeReg}}, `refusing member ".": it names the volume itself but is not a directory`},
		{[]*tar.Header{sym("./", "/etc")}, `refusing member "./": it names the volume itself but is not a directory`},
	} {
		p := write(t, append([]*tar.Header{dir("./")}, tc.hdrs...)...)
		_, err := checkTarFile(p)
		require.Error(t, err, tc.want)
		assert.Equal(t, p+": "+tc.want, err.Error())
	}
}

// A volume holding an absolute symlink exports, passes the tar check,
// and imports back with the link as it was.
func TestVolumeExportImport_RoundTripsAnAbsoluteSymlink(t *testing.T) {
	g := newVolumeGuest(t, 0)
	vol := folderOf(t, map[string]string{"app/main.py": "print()"})
	require.NoError(t, os.MkdirAll(filepath.Join(vol, "venv", "bin"), 0o755))
	require.NoError(t, os.Symlink("/usr/bin/python3", filepath.Join(vol, "venv", "bin", "python")))
	archive := filepath.Join(t.TempDir(), "v.tar")
	require.NoError(t, exportVolume(context.Background(), g.ssh, "data", vol, archive))

	require.NoError(t, tarCheckErr(checkTarFile(archive)))
	into := t.TempDir()
	require.NoError(t, importVolume(g.ssh, "data", into, archive, nil, false, false, false))

	assert.Equal(t, treeOf(t, vol), treeOf(t, into))
	link, err := os.Readlink(filepath.Join(into, "venv", "bin", "python"))
	require.NoError(t, err)
	assert.Equal(t, "/usr/bin/python3", link)
}

// A folder's stream names everything relative to it, keeps permission
// bits, and carries symlinks as links, never what they point at, even
// outside the folder; the folder itself has no entry.
func TestPlanFolderTar(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o700))
	writeFileMode(t, filepath.Join(src, "run.sh"), "#!/bin/sh\n", 0o755)
	writeFileMode(t, filepath.Join(src, "sub", "secret"), "s", 0o600)
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(src, "out")))
	require.NoError(t, os.Symlink("../run.sh", filepath.Join(src, "sub", "in")))

	entries, err := planFolderTar(src)
	require.NoError(t, err)

	got := map[string]*tar.Header{}
	for _, e := range entries {
		assert.False(t, filepath.IsAbs(e.hdr.Name), e.hdr.Name)
		assert.False(t, strings.Contains(e.hdr.Name, ".."), e.hdr.Name)
		got[e.hdr.Name] = e.hdr
	}
	assert.ElementsMatch(t, []string{"./run.sh", "./sub/", "./sub/secret", "./out", "./sub/in"}, keysOf(got))
	assert.Equal(t, int64(0o755), got["./run.sh"].Mode)
	assert.Equal(t, int64(0o700), got["./sub/"].Mode)
	assert.Equal(t, int64(0o600), got["./sub/secret"].Mode)
	assert.Equal(t, byte(tar.TypeSymlink), got["./out"].Typeflag)
	assert.Equal(t, "/etc/passwd", got["./out"].Linkname)
	assert.Equal(t, "../run.sh", got["./sub/in"].Linkname)

	// Extracted, the stream rebuilds the folder: modes and links.
	g := newVolumeGuest(t, 0)
	vol := t.TempDir()
	require.NoError(t, importVolume(g.ssh, "data", vol, src, entries, true, false, false))
	assert.Equal(t, os.FileMode(0o755), fileMode(t, filepath.Join(vol, "run.sh")))
	assert.Equal(t, os.FileMode(0o600), fileMode(t, filepath.Join(vol, "sub", "secret")))
	link, err := os.Readlink(filepath.Join(vol, "out"))
	require.NoError(t, err)
	assert.Equal(t, "/etc/passwd", link)
}

func keysOf(m map[string]*tar.Header) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A project whose VM is not running is refused before anything else.
func TestVolumeTransfer_NeedsTheProjectRunning(t *testing.T) {
	startResolveDaemon(t).Running = false
	volumeProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	src := folderOf(t, map[string]string{"f": "x"})

	for _, err := range []error{
		runE(volumeImportCmd, []string{"data", src}),
		runE(volumeExportCmd, []string{"data", filepath.Join(t.TempDir(), "v.tar")}),
	} {
		require.Error(t, err)
		assert.Equal(t, "project p is not running; devm start first", err.Error())
	}
}

// A name devm.yaml does not declare, an orphan's included, is refused
// before any ssh: the attach the ssh needs is never asked for.
func TestVolumeTransfer_RefusesAnUndeclaredName(t *testing.T) {
	startResolveDaemon(t).Running = true
	volumeProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	volumeImage(t, "old")
	bootVolumes(t, "data")
	src := folderOf(t, map[string]string{"f": "x"})

	for _, name := range []string{"nope", "old"} {
		for _, err := range []error{
			runE(volumeImportCmd, []string{name, src}),
			runE(volumeExportCmd, []string{name, filepath.Join(t.TempDir(), "v.tar")}),
		} {
			require.Error(t, err, name)
			assert.Equal(t, "volume "+name+" is not declared in devm.yaml", err.Error())
		}
	}
}

// --replace with a file that is not a tar is refused on the Mac, before
// the question and before the attach: the guest script, which would
// empty the volume, never runs.
func TestVolumeImport_ReplaceWithANonTarNeverReachesTheGuest(t *testing.T) {
	startResolveDaemon(t).Running = true
	volumeProject(t, "project:\n  name: p\nvolumes:\n  data: {path: /var/lib/data}\n")
	notTar := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(notTar, bytes.Repeat([]byte("not a tar file\n"), 100), 0o644))

	err := runVolumeImport(context.Background(), cfg, "data", notTar, true, true, io.Discard)

	require.Error(t, err)
	assert.Contains(t, err.Error(), notTar+" is not a readable tar file")
}

// tarCheckErr is checkTarFile's error alone.
func tarCheckErr(_ []string, err error) error { return err }

// committedRepo is a git work tree, at its real path, with a commit
// checked out.
func committedRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", "first")
	return dir
}

// A folder imported into a repo must be the top of a git work tree with
// a commit checked out, as the repo's next start requires; git on the
// Mac says so. A symlink to a checkout is one.
func TestRequireFolderCheckout(t *testing.T) {
	gittest.Isolate(t)
	repo := committedRepo(t)
	require.NoError(t, requireFolderCheckout("app", repo))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(repo, link))
	require.NoError(t, requireFolderCheckout("app", link))

	unborn := t.TempDir()
	gittest.Run(t, unborn, "init", "-q")
	inside := filepath.Join(repo, "sub")
	require.NoError(t, os.Mkdir(inside, 0o755))
	for src, why := range map[string]string{
		folderOf(t, map[string]string{"f": "x"}): "is not the top of a git work tree",
		inside:                                   "is not the top of a git work tree",
		unborn:                                   "has no commit checked out",
	} {
		err := requireFolderCheckout("app", src)
		require.Error(t, err, src)
		assert.Equal(t, "repo app must hold a git checkout, and "+src+" "+why+": the next start would refuse the repo. "+
			"Import a full clone of the repo with a commit checked out, or a tar of one, as `devm volume export` writes", err.Error())
	}

	// A worktree passes git on the Mac, but its .git is a file naming a
	// git directory the import does not carry.
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, repo, "worktree", "add", "-q", wt)
	err := requireFolderCheckout("app", wt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repo app must hold a git checkout, and "+wt+" is a git worktree or submodule (its .git is a file, \"gitdir: ")
	assert.Contains(t, err.Error(), "Import a full clone of the repo")
}

// A tar imported into a repo has its contents handed to the devm user,
// as a folder's are, so the guest's git, run as devm, owns the checkout
// whatever uid the tar was made with. Its mount root, the work tree's
// top, whose owner git also checks, is the devm user's too, even when
// the tar's "." entry names another uid; nothing follows a symlink. A
// plain volume's root takes the tar's "." owner, as before.
func TestVolumeImport_RepoTarIsOwnedByDevm(t *testing.T) {
	write := func(t *testing.T) string {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Uid: os.Getuid(), Gid: os.Getgid()}))
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./.git/HEAD", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2, Uid: os.Getuid(), Gid: os.Getgid()}))
		_, err := tw.Write([]byte("x\n"))
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		file := filepath.Join(t.TempDir(), "repo.tar")
		require.NoError(t, os.WriteFile(file, buf.Bytes(), 0o644))
		return file
	}
	chowns := func(t *testing.T, g volumeGuest) (devm []string, reference []string) {
		for _, line := range strings.Split(strings.TrimSpace(readLog(t, g.chownLog)), "\n") {
			f := strings.Fields(line)
			switch {
			case len(f) > 2 && f[0] == "-h":
				assert.Equal(t, "devm:devm", f[1])
				devm = append(devm, f[2:]...)
			case len(f) == 2 && strings.HasPrefix(f[0], "--reference="):
				reference = append(reference, strings.TrimPrefix(f[0], "--reference=")+" "+f[1])
			default:
				t.Errorf("unexpected chown %q", line)
			}
		}
		return devm, reference
	}

	g := newVolumeGuest(t, 0)
	vol := t.TempDir()
	require.NoError(t, importVolume(g.ssh, "app", vol, write(t), nil, false, true, false))
	stage := vol + "/" + importStage
	devm, reference := chowns(t, g)
	assert.ElementsMatch(t, []string{stage + "/" + importStageMarker, stage + "/.git", stage + "/.git/HEAD", vol}, devm)
	assert.Equal(t, []string{vol + " " + stage}, reference, "the root's owner is never copied from the tar")

	g = newVolumeGuest(t, 0)
	vol = t.TempDir()
	require.NoError(t, importVolume(g.ssh, "data", vol, write(t), nil, false, false, false))
	stage = vol + "/" + importStage
	devm, reference = chowns(t, g)
	assert.Empty(t, devm)
	assert.Equal(t, []string{vol + " " + stage, stage + " " + vol}, reference)
}

// A tar imported into a repo must hold .git/HEAD at its top, as a tar
// of a checkout does, whichever way its members are spelled.
func TestRequireTarCheckout(t *testing.T) {
	write := func(t *testing.T, names ...string) string {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, n := range names {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644}))
		}
		require.NoError(t, tw.Close())
		p := filepath.Join(t.TempDir(), "v.tar")
		require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o644))
		return p
	}
	for _, head := range []string{"./.git/HEAD", ".git/HEAD"} {
		p := write(t, "./README", head)
		members, err := checkTarFile(p)
		require.NoError(t, err)
		require.NoError(t, requireTarCheckout("app", p, members), head)
	}
	for _, names := range [][]string{{"./README"}, {"./sub/.git/HEAD"}, {"./.git/config"}} {
		p := write(t, names...)
		members, err := checkTarFile(p)
		require.NoError(t, err)
		err = requireTarCheckout("app", p, members)
		require.Error(t, err, names)
		assert.Contains(t, err.Error(), "has no .git/HEAD at its top, so it is not a tar of a git checkout", names)
	}
}

// An import into a repo from a folder or tar that is not a checkout is
// refused on the Mac, --replace or not, before the question and before
// anything reaches the guest; a volume takes the same folder.
func TestVolumeImport_RepoRefusesANonCheckoutBeforeTheGuest(t *testing.T) {
	startResolveDaemon(t).Running = true
	volumeProject(t, "project:\n  name: p\nrepos:\n  app:\n    url: https://example.com/app.git\n    primary: true\nvolumes:\n  data: {path: /var/lib/data}\n")
	folder := folderOf(t, map[string]string{"f": "x"})
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./f", Typeflag: tar.TypeReg, Mode: 0o644}))
	require.NoError(t, tw.Close())
	tarFile := filepath.Join(t.TempDir(), "v.tar")
	require.NoError(t, os.WriteFile(tarFile, buf.Bytes(), 0o644))

	for _, src := range []string{folder, tarFile} {
		for _, replace := range []bool{false, true} {
			err := runVolumeImport(context.Background(), cfg, "app", src, replace, false, io.Discard)
			require.Error(t, err, src)
			assert.Contains(t, err.Error(), "repo app must hold a git checkout, and "+src, src)
		}
	}

	err := runVolumeImport(context.Background(), cfg, "data", folder, false, true, io.Discard)
	require.Error(t, err, "the volume gets past the check, to the guest this test has none of")
	assert.NotContains(t, err.Error(), "must hold a git checkout")
}
