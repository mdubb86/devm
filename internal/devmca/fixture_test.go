//go:build devmcafixture

package devmca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

// TestEmitBrowserFixture writes a browser root made by
// LoadOrGenerateBrowser, and leaves signed with its key, for the macOS
// keychain pin (e2e/test_macos_contract_03_keychain_trust.py), so that
// pin checks macOS against the constraints exactly as devm encodes them.
// Run only by that pin:
//
//	go test -tags devmcafixture -run '^TestEmitBrowserFixture$' -count=1 ./internal/devmca
//
// Inputs (all required): DEVMCA_FIXTURE_OUT (existing dir),
// DEVMCA_FIXTURE_NAME (identity name; the root's CN derives from it),
// DEVMCA_FIXTURE_TLD, DEVMCA_FIXTURE_DNS_LEAVES and
// DEVMCA_FIXTURE_IP_LEAVES (comma-separated). Writes root.crt, root.cn
// and <name>.crt per leaf. The root key stays in the test's temp HOME
// and is deleted with it.
func TestEmitBrowserFixture(t *testing.T) {
	env := func(k string) string {
		v, ok := os.LookupEnv(k)
		require.True(t, ok, "%s must be set", k)
		require.NotEmpty(t, v, "%s must not be empty", k)
		return v
	}
	out := env("DEVMCA_FIXTURE_OUT")
	cfg := identity.Config{Name: env("DEVMCA_FIXTURE_NAME"), TLD: env("DEVMCA_FIXTURE_TLD")}
	dnsLeaves := strings.Split(env("DEVMCA_FIXTURE_DNS_LEAVES"), ",")
	ipLeaves := strings.Split(env("DEVMCA_FIXTURE_IP_LEAVES"), ",")

	t.Setenv("HOME", t.TempDir())
	ca, err := LoadOrGenerateBrowser(cfg)
	require.NoError(t, err)

	write := func(name string, data []byte) {
		require.NoError(t, os.WriteFile(filepath.Join(out, name), data, 0644))
	}
	write(rootCertFile, ca.RootPEM())
	write("root.cn", []byte(ca.rootCert.Subject.CommonName))

	for _, host := range dnsLeaves {
		leaf, err := ca.signLeaf(host)
		require.NoError(t, err)
		write(host+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]}))
	}
	for _, addr := range ipLeaves {
		ip := net.ParseIP(addr)
		require.NotNil(t, ip, "bad IP leaf %q", addr)
		write(addr+".crt", signIPLeaf(t, ca, ip))
	}
}

// signIPLeaf signs a leaf whose only SAN is ip, with the same validity
// and usages signLeaf gives a DNS leaf.
func signIPLeaf(t *testing.T, ca *CA, ip net.IP) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := newSerial()
	require.NoError(t, err)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: ip.String()},
		NotBefore:    now.Add(-notBeforeBackdate),
		NotAfter:     now.AddDate(0, 0, leafDays),
		IPAddresses:  []net.IP{ip},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.rootCert, &key.PublicKey, ca.rootKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
