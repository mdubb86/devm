package operator

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
)

// newSSHConfigTest is a view, not reading any host, whose ssh_config
// writer writes under a fresh HOME with the daemon's runtime dir in it.
func newSSHConfigTest(t *testing.T) *operatorView {
	view, _ := newSSHConfigWriterTest(t)
	return view
}

// newSSHConfigWriterTest is newSSHConfigTest, with its writer.
func newSSHConfigWriterTest(t *testing.T) (*operatorView, *operatorSSHConfig) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-sshcfg-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	view := newOperatorView(identity.Prod.TLD)
	return view, newOperatorSSHConfig(identity.Prod, view)
}

// A full state that brings the view to an attach's settled revision
// ends the attach's hold: the view alone says whether p runs.
func TestSSHConfig_FullSyncSettlesAnAttach(t *testing.T) {
	view, c := newSSHConfigWriterTest(t)
	require.NoError(t, c.attach("p", 10))
	require.Equal(t, []string{"Host devm-p"}, sshConfigHosts(t))

	view.take(&hostv1.ProjectRecord{Project: "q", VmRunning: true, Revision: 10}, false)
	view.resynced(10, map[string]bool{"q": true})
	assert.Equal(t, []string{"Host devm-q"}, sshConfigHosts(t))
}

// Attaches racing the view's records leave the file with every project
// attached to and every one the view reports running.
func TestSSHConfig_AttachRacingTheListener(t *testing.T) {
	view, c := newSSHConfigWriterTest(t)
	const n = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range n {
			view.put(&hostv1.ProjectRecord{Project: fmt.Sprintf("q%03d", i), VmRunning: true, Revision: uint64(i + 1)})
		}
	}()
	go func() {
		defer wg.Done()
		for i := range n {
			assert.NoError(t, c.attach(fmt.Sprintf("p%03d", i), 1000))
		}
	}()
	wg.Wait()
	var want []string
	for _, prefix := range []string{"p", "q"} {
		for i := range n {
			want = append(want, fmt.Sprintf("Host devm-%s%03d", prefix, i))
		}
	}
	assert.Equal(t, want, sshConfigHosts(t))
}

// sshConfigText is devm's ssh_config, or "" when there is none.
func sshConfigText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(sshconfig.Path(identity.Prod))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(b)
}

// sshConfigHosts are the Host lines of devm's ssh_config.
func sshConfigHosts(t *testing.T) []string {
	t.Helper()
	var hosts []string
	for line := range strings.SplitSeq(sshConfigText(t), "\n") {
		if strings.HasPrefix(line, "Host ") {
			hosts = append(hosts, line)
		}
	}
	return hosts
}

func TestSSHConfig_FollowsTheViewsRunningSet(t *testing.T) {
	view := newSSHConfigTest(t)

	view.put(&hostv1.ProjectRecord{Project: "p1", VmRunning: true, Revision: 1})
	view.put(&hostv1.ProjectRecord{Project: "p2", VmRunning: true, Revision: 2})
	view.put(&hostv1.ProjectRecord{Project: "idle", Revision: 3})
	assert.Equal(t, []string{"Host devm-p1", "Host devm-p2"}, sshConfigHosts(t))

	view.put(&hostv1.ProjectRecord{Project: "p1", Revision: 4})
	assert.Equal(t, []string{"Host devm-p2"}, sshConfigHosts(t))

	view.drop("p2", 5)
	assert.Empty(t, sshConfigHosts(t))
}

// A record that leaves the running set as it was does not rewrite the
// file.
func TestSSHConfig_SameRunningSetIsNotRewritten(t *testing.T) {
	view := newSSHConfigTest(t)
	view.put(&hostv1.ProjectRecord{Project: "p", VmRunning: true, Revision: 1})
	require.NoError(t, os.WriteFile(sshconfig.Path(identity.Prod), []byte("marker\n"), 0o644))

	view.put(&hostv1.ProjectRecord{Project: "p", VmRunning: true, AddressBound: true, Revision: 2})
	view.put(&hostv1.ProjectRecord{Project: "idle", Revision: 3})
	assert.Equal(t, "marker\n", sshConfigText(t))
}

// Each full state rewrites the file, though the running set it brings
// is the one last written: a restart clears what the previous daemon
// left of a project no longer running.
func TestSSHConfig_RewrittenOnFullSync(t *testing.T) {
	view := newSSHConfigTest(t)
	require.NoError(t, sshconfig.Emit(identity.Prod, []sshconfig.Entry{{Name: "old"}}))
	require.Equal(t, []string{"Host devm-old"}, sshConfigHosts(t))

	view.resynced(1, map[string]bool{})
	assert.Empty(t, sshConfigHosts(t))

	view.take(&hostv1.ProjectRecord{Project: "p", VmRunning: true, Revision: 2}, false)
	require.NoError(t, sshconfig.Emit(identity.Prod, nil))
	view.resynced(2, map[string]bool{"p": true})
	assert.Equal(t, []string{"Host devm-p"}, sshConfigHosts(t))
}

// A write the listener cannot make is logged as a failure.
func TestSSHConfig_ListenerFailureIsLogged(t *testing.T) {
	view := newSSHConfigTest(t)
	logged := captureDaemonErrors(t)
	dir := identity.Prod.RuntimeDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	view.put(&hostv1.ProjectRecord{Project: "p", VmRunning: true, Revision: 1})
	assert.Contains(t, logged.String(), "ssh_config: write the entries of [p]")
	assert.Contains(t, logged.String(), "permission denied")
}
