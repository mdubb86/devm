package host

import (
	"context"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)

// buildGrowRootScript grows the guest root partition and ext4
// filesystem to fill the virtual disk. Run once on a freshly-cloned
// VM whose disk was enlarged via tart SetDiskSize. growpart, sfdisk,
// and resize2fs live in /sbin, which is not on the default PATH.
// growpart exits non-zero when the partition is already at max, which
// is fine — resize2fs is then a safe no-op. A real resize2fs failure
// still aborts (set -e).
func buildGrowRootScript() string {
	return `set -eo pipefail
PATH=/usr/sbin:/sbin:$PATH growpart /dev/vda 1 || true
PATH=/usr/sbin:/sbin:$PATH resize2fs /dev/vda1
`
}

// growRootFS runs buildGrowRootScript as root in name's guest.
func growRootFS(ctx context.Context, guest guestexec.GuestExec, name string) error {
	root := "root"
	stdout := tart.NewLimitedBuffer("stdout", tart.ExecOutputLimit)
	stderr := tart.NewLimitedBuffer("stderr", tart.ExecOutputLimit)
	code, err := guest.Run(ctx, name, guestexec.Command{
		Argv:   []string{"bash", "-s"},
		User:   &root,
		Stdin:  strings.NewReader(buildGrowRootScript()),
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return fmt.Errorf("grow the root filesystem: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("grow the root filesystem: exited %d\n%s%s", code, stdout.String(), stderr.String())
	}
	return nil
}
