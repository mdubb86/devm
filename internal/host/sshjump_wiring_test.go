package host

import (
	"net"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
)

func TestStartSSHJumpListeners_BindsAndIsIdempotent(t *testing.T) {
	runtimeDir := t.TempDir()
	_, guestCA := newTestCAs(t, identity.Prod)
	p := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	j1, b1, err := p.StartSSHJumpListeners("projX", runtimeDir, []schema.ResolvedSSHTarget{
		{Alias: "a", HostName: "127.0.0.1", Port: 22},
	})
	if err != nil {
		t.Fatal(err)
	}
	if j1 == 0 || b1 == 0 {
		t.Fatalf("ports zero: %d %d", j1, b1)
	}

	j2, b2, err := p.StartSSHJumpListeners("projX", runtimeDir, []schema.ResolvedSSHTarget{
		{Alias: "a", HostName: "127.0.0.1", Port: 22},
	})
	if err != nil {
		t.Fatal(err)
	}
	if j1 != j2 || b1 != b2 {
		t.Fatalf("idempotent bind changed ports: (%d,%d) → (%d,%d)", j1, b1, j2, b2)
	}
	p.StopProjectListeners("projX")
}

func TestStartSSHJumpListeners_AllowsConnectionWithProjectKey(t *testing.T) {
	runtimeDir := t.TempDir()
	_, guestCA := newTestCAs(t, identity.Prod)
	p := NewProxyServer(identity.Prod, route.New(identity.Prod.TLD), guestCA)

	// Also start a fake target the jump will allowlist.
	tgt, _ := net.Listen("tcp", "127.0.0.1:0")
	defer tgt.Close()
	tgtPort := tgt.Addr().(*net.TCPAddr).Port

	jumpPort, _, err := p.StartSSHJumpListeners("projX", runtimeDir, []schema.ResolvedSSHTarget{
		{Alias: "target", HostName: "127.0.0.1", Port: tgtPort},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.StopProjectListeners("projX")

	// Load the per-project client key that Start just created.
	privBytes, _, err := LoadOrCreateProjectJumpKey(runtimeDir, "projX")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.ParsePrivateKey(privBytes)
	if err != nil {
		t.Fatal(err)
	}

	// And the matching host key.
	hostSigner, err := LoadOrCreateJumpHostKey(runtimeDir)
	if err != nil {
		t.Fatal(err)
	}

	client, err := ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(jumpPort)), &ssh.ClientConfig{
		User:            "devm",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
		Timeout:         3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	conn, err := client.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(tgtPort)))
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
