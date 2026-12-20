package host

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/require"
)

// floodingTart is a tart whose every exec writes far past
// tart.ExecOutputLimit to stderr.
func floodingTart(t *testing.T) *tart.Tart {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-tart")
	script := "#!/bin/sh\ncat >/dev/null\nhead -c " + strconv.Itoa(4*tart.ExecOutputLimit) + " /dev/zero >&2\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr
}

// A live packages converge whose guest floods its output fails with
// the limit's error.
func TestApplyPackages_GuestOutputPastTheLimitFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := &realPackagesApplier{tr: floodingTart(t)}
	err := a.ApplyPackages(context.Background(), "vm", schema.Config{}, t.TempDir(), []string{"jq"}, nil)
	var over *tart.OutputLimitError
	require.ErrorAs(t, err, &over)
}

// A guest bundle refresh whose guest floods its output fails with the
// limit's error.
func TestRefreshBundlePipe_GuestOutputPastTheLimitFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	b := &guestBundleRefresh{snap: &StateSnapshot{}, tar: []byte("x")}
	_, err := b.pipe(context.Background(), identity.Prod, NewStateCache(), floodingTart(t), "p")
	var over *tart.OutputLimitError
	require.ErrorAs(t, err, &over)
}
