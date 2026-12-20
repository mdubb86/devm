package host

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/softnet"
)

// TestDiscoverSoftnet_RebuildsStateForRehydratedProjects covers the
// daemon-restart adopt path: discoverSoftnet runs after AdoptIronProxies
// has rehydrated ironProxyState, and must rebuild softnetState (in-memory
// only, so empty after a restart) for every project it finds there — the
// running VM's softnet child is still alive (setsid'd, survives daemon
// death) and needs its control socket re-registered so
// beginProvisioning and endProvisioning work again without a
// fresh startVM. It pushes the project no FORWARDING policy: a project
// with no address gets its first push from SetProjectAddress, which
// binds the guest-origin ports the policy carries.
func TestDiscoverSoftnet_RebuildsStateForRehydratedProjects(t *testing.T) {
	const projectID = "discover-proj"
	t.Setenv("HOME", t.TempDir())

	ironProxyState.put(projectID, projectInfo{
		HTTPPort: 8080, HTTPSPort: 8443, DNSPort: 8053,
	})
	t.Cleanup(func() { ironProxyState.del(projectID) })
	t.Cleanup(func() { softnetState.del(projectID) })

	// Stand in for the surviving softnet child. Production startVM
	// ensures SoftnetSockDir before binding (a fresh CI runner has no
	// prior devm run to create the /tmp/devm-softnet-<uid>/ dir); the
	// test skips startVM so it must create the dir itself.
	require.NoError(t, ensureSoftnetSockDir(SoftnetSockDir(identity.Prod)))
	sock := SoftnetControlSock(identity.Prod, projectID)
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer ln.Close()
	var others []string
	contract := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			if strings.Contains(line, `"op":"getContract"`) {
				// The drift probe is discoverSoftnet's last request.
				_, _ = c.Write([]byte(`{"ok":true,"sha":"` + softnet.ContractSHA + `"}` + "\n"))
				c.Close()
				close(contract)
				return
			}
			others = append(others, line)
			c.Close()
		}
	}()

	discoverSoftnet(context.Background(), identity.Prod)

	gotSock, ok := softnetState.get(projectID)
	assert.True(t, ok, "discoverSoftnet must register the project in softnetState")
	assert.Equal(t, sock, gotSock,
		"discoverSoftnet must re-put the deterministic control sock for every rehydrated project")

	select {
	case <-contract:
	case <-time.After(10 * time.Second):
		t.Fatal("discoverSoftnet never probed the softnet contract")
	}
	for _, line := range others {
		assert.NotContains(t, line, `"op":"setPolicy"`, "a project with no address is pushed no FORWARDING policy")
	}
}

// TestDiscoverSoftnet_NoRehydratedProjects_NoOp verifies discoverSoftnet
// is a harmless no-op when ironProxyState has nothing to walk — a clean
// daemon start with no VMs running, or one where AdoptIronProxies found
// no surviving iron-proxies.
func TestDiscoverSoftnet_NoRehydratedProjects_NoOp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	assert.NotPanics(t, func() {
		discoverSoftnet(context.Background(), identity.Prod)
	})
}
