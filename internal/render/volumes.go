package render

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/mdubb86/devm/internal/shellquote"
)

// VolumeMount is one repo or volume disk as the guest mounts it: the
// disk at Device holds the filesystem with UUID, mounted at GuestPath.
// Ready is whether devm finished setting the disk up before; a disk
// that is not ready is formatted and filled from scratch.
type VolumeMount struct {
	Name      string
	Device    string
	GuestPath string
	UUID      string
	Ready     bool
}

// devmHome is the guest user's home. Directories the mount script
// creates at or below it belong to devm, so the guest user can reach
// its own volumes; everywhere else they belong to root.
const devmHome = "/home/devm"

// DeviceFor returns the guest device of the disk attached at position
// (0-based) after the boot disk: tart shows extra disks as /dev/vdb,
// /dev/vdc, … in the order given. The caller keeps position under 24.
func DeviceFor(position int) string {
	return "/dev/vd" + string(rune('b'+position))
}

// VolumeMountScript returns a bash script, run as root via `bash -s`,
// that sets up, checks and mounts each disk at its guest path and grows
// its filesystem to the disk's size. Guest paths must be clean and
// absolute. It is safe to run again on a guest whose disks are already
// mounted. Outer paths mount first, so a volume nested in another lands
// on the outer one's filesystem. It prints one line per volume,
// `volume <name>: formatted|mounted|already mounted`, and sends every
// tool's own output to stderr.
func VolumeMountScript(mounts []VolumeMount) string {
	ordered := append([]VolumeMount(nil), mounts...)
	sort.SliceStable(ordered, func(i, j int) bool {
		di, dj := strings.Count(ordered[i].GuestPath, "/"), strings.Count(ordered[j].GuestPath, "/")
		if di != dj {
			return di < dj
		}
		return ordered[i].GuestPath < ordered[j].GuestPath
	})
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	for _, m := range ordered {
		writeVolumeMount(&b, m)
	}
	return b.String()
}

func writeVolumeMount(b *strings.Builder, m VolumeMount) {
	name := shellquote.Quote(m.Name)
	dev := shellquote.Quote(m.Device)
	p := shellquote.Quote(m.GuestPath)
	id := shellquote.Quote(m.UUID)
	stageDir := "/run/devm-volumes/" + m.Name
	stage := shellquote.Quote(stageDir)
	lostFound := shellquote.Quote(m.GuestPath + "/lost+found")
	fail := func(indent, format string, args ...string) {
		fmt.Fprintf(b, "%sprintf %s %s >&2\n%sexit 1\n", indent,
			shellquote.Quote("volume %s: "+format+`\n`), strings.Join(append([]string{name}, args...), " "), indent)
	}
	checkFS := func(indent, flags string) {
		fmt.Fprintf(b, "%src=0\n%se2fsck %s %s >&2 || rc=$?\n%sif [ \"$rc\" -ge 4 ]; then\n", indent, indent, flags, dev, indent)
		fail(indent+"  ", "filesystem check failed (e2fsck exit %s)", `"$rc"`)
		fmt.Fprintf(b, "%sfi\n", indent)
	}

	fmt.Fprintf(b, "if [ ! -b %s ]; then\n", dev)
	fail("  ", "disk %s is missing", dev)
	b.WriteString("fi\n")
	// A symlink anywhere in PATH, the last component included, would
	// send the mount and the first-setup copy somewhere else.
	fmt.Fprintf(b, "real=$(realpath -m %s)\n", p)
	fmt.Fprintf(b, "if [ \"$real\" != %s ]; then\n", p)
	fail("  ", "%s resolves to %s; refusing to mount through a symlink", p, `"$real"`)
	b.WriteString("fi\n")

	fmt.Fprintf(b, "if mountpoint -q %s; then\n", p)
	fmt.Fprintf(b, "  src=$(findmnt -no SOURCE %s)\n", p)
	fmt.Fprintf(b, "  if [ \"$src\" != %s ]; then\n", dev)
	fail("    ", "%s is mounted from %s, expected %s", p, `"$src"`, dev)
	b.WriteString("  fi\n")
	fmt.Fprintf(b, "  resize2fs %s >&2\n", dev)
	fmt.Fprintf(b, "  printf 'volume %%s: already mounted\\n' %s\n", name)
	b.WriteString("else\n")
	if m.Ready {
		b.WriteString("  status=mounted\n  rc=0\n")
		fmt.Fprintf(b, "  fstype=$(blkid -p -s TYPE -o value %s) || rc=$?\n", dev)
		b.WriteString("  if [ \"$rc\" -ne 0 ] || [ -z \"$fstype\" ]; then\n")
		fail("    ", "disk %s has no filesystem but devm set it up before; refusing to format it", dev)
		b.WriteString("  fi\n")
		b.WriteString("  if [ \"$fstype\" != ext4 ]; then\n")
		fail("    ", "%s holds a %s filesystem, expected ext4", dev, `"$fstype"`)
		b.WriteString("  fi\n")
		fmt.Fprintf(b, "  fsuuid=$(blkid -p -s UUID -o value %s)\n", dev)
		fmt.Fprintf(b, "  if [ \"$fsuuid\" != %s ]; then\n", id)
		checkFS("    ", "-fy")
		fmt.Fprintf(b, "    tune2fs -U %s %s >&2\n", id, dev)
		b.WriteString("  fi\n")
	} else {
		// Not ready: a blank disk, or one an earlier, unfinished setup
		// left with the recorded UUID, is wiped and the setup redone. A
		// disk holding anything else is not devm's to wipe. The copy only
		// reads PATH.
		b.WriteString("  rc=0\n")
		fmt.Fprintf(b, "  probe=$(blkid -p -o export %s) || rc=$?\n", dev)
		b.WriteString("  if [ \"$rc\" -eq 0 ]; then\n")
		b.WriteString("    fsuuid=$(printf '%s\\n' \"$probe\" | sed -n 's/^UUID=//p')\n")
		b.WriteString("    if [ -z \"$fsuuid\" ]; then\n")
		b.WriteString("      sig=$(printf '%s\\n' \"$probe\" | sed -n 's/^TYPE=//p')\n")
		b.WriteString("      if [ -z \"$sig\" ]; then\n")
		b.WriteString("        sig=$(printf '%s\\n' \"$probe\" | sed -n 's/^PTTYPE=//p')\n")
		b.WriteString("      fi\n")
		fail("      ", "disk %s holds a %s signature devm did not create for this volume; refusing to wipe it", dev, `"$sig"`)
		b.WriteString("    fi\n")
		fmt.Fprintf(b, "    if [ \"$fsuuid\" != %s ]; then\n", id)
		fail("      ", "disk %s holds a filesystem devm did not create for this volume (UUID %s); refusing to wipe it", dev, `"$fsuuid"`)
		b.WriteString("    fi\n")
		// blkid exits 2 when it finds nothing: a blank disk.
		b.WriteString("  elif [ \"$rc\" -ne 2 ]; then\n")
		fail("    ", "blkid could not read %s (exit %s)", dev, `"$rc"`)
		b.WriteString("  fi\n")
		b.WriteString("  status=formatted\n")
		fmt.Fprintf(b, "  wipefs -a %s >&2\n", dev)
		fmt.Fprintf(b, "  mkfs.ext4 -q -U %s %s >&2\n", id, dev)
		fmt.Fprintf(b, "  mkdir -p %s\n", stage)
		fmt.Fprintf(b, "  mount %s %s\n", dev, stage)
		fmt.Fprintf(b, "  rm -rf %s\n", shellquote.Quote(stageDir+"/lost+found"))
		fmt.Fprintf(b, "  if [ -e %s ]; then\n", p)
		fmt.Fprintf(b, "    entries=$(find %s -mindepth 1 -maxdepth 1 -print -quit)\n", p)
		b.WriteString("    if [ -n \"$entries\" ]; then\n")
		fmt.Fprintf(b, "      cp -a %s %s\n", shellquote.Quote(m.GuestPath+"/."), shellquote.Quote(stageDir+"/"))
		b.WriteString("    fi\n")
		fmt.Fprintf(b, "    chown --reference=%s %s\n", p, stage)
		fmt.Fprintf(b, "    chmod --reference=%s %s\n", p, stage)
		b.WriteString("  else\n")
		fmt.Fprintf(b, "    chown devm:devm %s\n", stage)
		fmt.Fprintf(b, "    chmod 0755 %s\n", stage)
		b.WriteString("  fi\n")
		fmt.Fprintf(b, "  umount %s\n", stage)
		fmt.Fprintf(b, "  rmdir %s\n", stage)
	}
	checkFS("  ", "-p")
	for _, dir := range ancestors(m.GuestPath) {
		fmt.Fprintf(b, "  [ -d %s ] || install -d %s%s\n", shellquote.Quote(dir), ownerFlags(dir), shellquote.Quote(dir))
	}
	fmt.Fprintf(b, "  [ -e %s ] || install -d -o devm -g devm %s\n", p, p)
	fmt.Fprintf(b, "  mount -o discard %s %s\n", dev, p)
	// e2fsck recreates lost+found when it is missing.
	fmt.Fprintf(b, "  if [ -d %s ]; then\n", lostFound)
	fmt.Fprintf(b, "    lost=$(find %s -mindepth 1 -maxdepth 1 -print -quit)\n", lostFound)
	b.WriteString("    if [ -z \"$lost\" ]; then\n")
	fmt.Fprintf(b, "      rmdir %s\n", lostFound)
	b.WriteString("    else\n")
	fmt.Fprintf(b, "      printf %s %s %s >&2\n", shellquote.Quote(`volume %s: %s holds recovered files; leaving it\n`), name, lostFound)
	b.WriteString("    fi\n")
	b.WriteString("  fi\n")
	fmt.Fprintf(b, "  resize2fs %s >&2\n", dev)
	fmt.Fprintf(b, "  printf 'volume %%s: %%s\\n' %s \"$status\"\n", name)
	b.WriteString("fi\n")
}

// ancestors returns the directories above guestPath, outermost first,
// leaving out the root.
func ancestors(guestPath string) []string {
	var dirs []string
	for dir := path.Dir(guestPath); dir != "/" && dir != "."; dir = path.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	return dirs
}

func ownerFlags(dir string) string {
	if dir == devmHome || strings.HasPrefix(dir, devmHome+"/") {
		return "-o devm -g devm "
	}
	return ""
}
