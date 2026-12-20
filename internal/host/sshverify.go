package host

import (
	"bytes"
	"fmt"
	"net"
	"time"

	"golang.org/x/crypto/ssh"
)

// sshVerifyAddr maps a ProjectIP to the endpoint the reconcile-time
// host-key verify dials. Var so tests can redirect :22 (root-only to
// bind on pool IPs) to fake sshd listeners on ephemeral ports.
var sshVerifyAddr = func(projectIP string) string {
	return net.JoinHostPort(projectIP, "22")
}

// sshVerifyTimeout bounds one host-key verify: the dial and the
// handshake.
const sshVerifyTimeout = 4 * time.Second

// verifySSHHostKey dials addr expecting an SSH server that presents
// expectedPub (authorized_keys format — the project's managed
// ssh_host_ed25519_key.pub). Auth is never attempted with real
// credentials; the handshake's key exchange alone proves which host
// key the listener holds. Returns nil on a match; a fingerprint-
// carrying "host key mismatch" error when a foreign SSH server
// answers; a handshake error when the listener isn't speaking SSH.
func verifySSHHostKey(addr string, expectedPub []byte, timeout time.Duration) error {
	want, _, _, _, err := ssh.ParseAuthorizedKey(expectedPub)
	if err != nil {
		return fmt.Errorf("parse expected host key: %w", err)
	}

	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	var presented ssh.PublicKey
	clientCfg := &ssh.ClientConfig{
		User: "devm",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			presented = key
			return nil // record and continue; the comparison happens below
		},
		// Pin the negotiation to the expected key's algorithm. The
		// guest sshd holds several host keys (ed25519, ECDSA, RSA) and
		// devm manages only the ed25519 one — left to its default
		// preference order, the handshake can negotiate a different
		// algorithm and present a key that is genuinely the guest's
		// yet compares as "foreign", turning a healthy endpoint into a
		// false cross-wire. (OpenSSH avoids this the same way: a
		// known_hosts entry steers the algorithm choice.)
		HostKeyAlgorithms: []string{want.Type()},
		Timeout:           timeout,
	}
	// No auth methods: the handshake completes key exchange (running
	// the callback above), then fails authentication — which is fine,
	// the host key is all this probe is after.
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	if err == nil {
		// Auth unexpectedly succeeded (e.g. a server allowing "none");
		// the key was still captured.
		go ssh.DiscardRequests(reqs)
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.Prohibited, "probe")
			}
		}()
		_ = c.Close()
	}
	if presented == nil {
		return fmt.Errorf("ssh handshake with %s failed before key exchange (listener is not this project's sshd): %v", addr, err)
	}
	if !bytes.Equal(presented.Marshal(), want.Marshal()) {
		return &sshHostKeyMismatchError{Addr: addr, Presented: ssh.FingerprintSHA256(presented), Want: ssh.FingerprintSHA256(want)}
	}
	return nil
}

// sshHostKeyMismatchError means the SSH server at Addr completed key
// exchange with a host key other than the project's: a foreign server
// answers the address.
type sshHostKeyMismatchError struct {
	Addr, Presented, Want string
}

func (e *sshHostKeyMismatchError) Error() string {
	return fmt.Sprintf("host key mismatch at %s: listener presents %s, project expects %s — the address is answered by a foreign SSH server",
		e.Addr, e.Presented, e.Want)
}
