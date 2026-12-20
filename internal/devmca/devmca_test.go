package devmca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

// withTempHome points cfg.RuntimeDir() at a fresh temp dir so no test
// touches the real ~/Library/Application Support/<Name>/.
func withTempHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
}

func browserCA(t *testing.T, cfg identity.Config) *CA {
	t.Helper()
	ca, err := LoadOrGenerateBrowser(cfg)
	require.NoError(t, err)
	return ca
}

func guestCA(t *testing.T, cfg identity.Config) *CA {
	t.Helper()
	ca, err := LoadOrGenerateGuest(cfg)
	require.NoError(t, err)
	return ca
}

func rootPool(ca *CA) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.rootCert)
	return pool
}

func verifyLeaf(t *testing.T, ca *CA, cert *tls.Certificate, dnsName string) error {
	t.Helper()
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:     rootPool(ca),
		DNSName:   dnsName,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

// signRaw signs a leaf straight off the root key, bypassing
// GetCertificate's own TLD check, so the root's name constraints are
// the only thing standing between the leaf and a trusting client.
func signRaw(t *testing.T, ca *CA, tmpl *x509.Certificate) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	serial, err := newSerial()
	require.NoError(t, err)
	tmpl.SerialNumber = serial
	tmpl.NotBefore = now
	tmpl.NotAfter = now.Add(24 * time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.rootCert, &key.PublicKey, ca.rootKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return leaf
}

func requireNotAuthorizedForName(t *testing.T, err error) {
	t.Helper()
	var invalid x509.CertificateInvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, x509.CANotAuthorizedForThisName, invalid.Reason)
}

func TestBrowserCA_SignsHostUnderTLD(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "app.proj.test"})
	require.NoError(t, err)
	assert.NoError(t, verifyLeaf(t, ca, cert, "app.proj.test"))
}

func TestBrowserCA_RootRejectsOutsideName(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	leaf := signRaw(t, ca, &x509.Certificate{
		Subject:  pkix.Name{CommonName: "www.google.com"},
		DNSNames: []string{"www.google.com"},
	})
	_, err := leaf.Verify(x509.VerifyOptions{
		Roots:     rootPool(ca),
		DNSName:   "www.google.com",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	requireNotAuthorizedForName(t, err)
}

func TestBrowserCA_RootRejectsIPLeaf(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	leaf := signRaw(t, ca, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "1.2.3.4"},
		IPAddresses: []net.IP{net.ParseIP("1.2.3.4")},
	})
	_, err := leaf.Verify(x509.VerifyOptions{
		Roots:     rootPool(ca),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	requireNotAuthorizedForName(t, err)
}

func TestBrowserCA_GetCertificateRefusesOutsideTLD(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	for _, sni := range []string{"www.google.com", "", "nottest", "evil-test"} {
		t.Run(fmt.Sprintf("sni=%q", sni), func(t *testing.T) {
			cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: sni})
			assert.Nil(t, cert)
			var notPermitted *NameNotPermittedError
			require.ErrorAs(t, err, &notPermitted)
			assert.Equal(t, sni, notPermitted.Host)
			assert.Equal(t, identity.Prod.TLD, notPermitted.TLD)
		})
	}
}

func TestBrowserCA_GetCertificateAcceptsBareTLD(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.E2E)

	cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: identity.E2E.TLD})
	require.NoError(t, err)
	assert.NoError(t, verifyLeaf(t, ca, cert, identity.E2E.TLD))
}

func TestGuestCA_SignsAnyName(t *testing.T) {
	withTempHome(t)
	ca := guestCA(t, identity.Prod)

	cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "www.google.com"})
	require.NoError(t, err)
	assert.NoError(t, verifyLeaf(t, ca, cert, "www.google.com"))
}

func TestGuestCA_GetCertificateRequiresSNI(t *testing.T) {
	withTempHome(t)
	ca := guestCA(t, identity.Prod)

	_, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: ""})
	require.ErrorIs(t, err, ErrMissingSNI)
}

func TestCAs_AreDistinctAndPersist(t *testing.T) {
	withTempHome(t)
	b1 := browserCA(t, identity.Prod)
	b2 := browserCA(t, identity.Prod)
	g1 := guestCA(t, identity.Prod)
	g2 := guestCA(t, identity.Prod)

	assert.Equal(t, b1.RootPEM(), b2.RootPEM(), "browser root must be reloaded, not regenerated")
	assert.Equal(t, g1.RootPEM(), g2.RootPEM(), "guest root must be reloaded, not regenerated")
	assert.NotEqual(t, b1.RootPEM(), g1.RootPEM(), "browser and guest must be separate roots")

	onDisk, err := os.ReadFile(BrowserCertPath(identity.Prod))
	require.NoError(t, err)
	assert.Equal(t, b1.RootPEM(), onDisk)
	onDisk, err = os.ReadFile(GuestCertPath(identity.Prod))
	require.NoError(t, err)
	assert.Equal(t, g1.RootPEM(), onDisk)
}

func TestCA_FilesLiveUnderRuntimeDir(t *testing.T) {
	withTempHome(t)
	rt := identity.Prod.RuntimeDir()
	assert.Equal(t, filepath.Join(rt, "ca", "browser", "root.crt"), BrowserCertPath(identity.Prod))
	assert.Equal(t, filepath.Join(rt, "ca", "guest", "root.crt"), GuestCertPath(identity.Prod))
	assert.Equal(t, filepath.Join(rt, "ca", "guest", "root.key"), GuestKeyPath(identity.Prod))
}

func TestCA_RootKeysPersisted0600(t *testing.T) {
	withTempHome(t)
	browserCA(t, identity.Prod)
	guestCA(t, identity.Prod)

	for _, p := range []string{
		filepath.Join(browserDir(identity.Prod), rootKeyFile),
		GuestKeyPath(identity.Prod),
	} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), p)
	}
}

func TestCA_CorruptRootFailsInsteadOfRegenerating(t *testing.T) {
	withTempHome(t)
	browserCA(t, identity.Prod)
	require.NoError(t, os.WriteFile(BrowserCertPath(identity.Prod), []byte("garbage"), 0644))

	_, err := LoadOrGenerateBrowser(identity.Prod)
	require.Error(t, err)
	onDisk, err := os.ReadFile(BrowserCertPath(identity.Prod))
	require.NoError(t, err)
	assert.Equal(t, "garbage", string(onDisk), "a corrupt root must be left for inspection, not overwritten")
}

// writeBrowserRoot replaces the browser root on disk with a self-signed
// root built from tmpl, keeping key and cert matched.
func writeBrowserRoot(t *testing.T, cfg identity.Config, tmpl *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	serial, err := newSerial()
	require.NoError(t, err)
	tmpl.SerialNumber = serial
	tmpl.Subject = pkix.Name{CommonName: cfg.BrowserCACommonName()}
	tmpl.NotBefore = now
	tmpl.NotAfter = now.Add(24 * time.Hour)
	tmpl.IsCA = true
	tmpl.BasicConstraintsValid = true
	tmpl.KeyUsage = x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	dir := browserDir(cfg)
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, rootKeyFile),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, rootCertFile),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644))
}

func TestBrowserCA_LoadRefusesRootWithoutExpectedConstraints(t *testing.T) {
	cfg := identity.Prod
	cases := map[string]*x509.Certificate{
		"unconstrained": {},
		"not critical": {
			PermittedDNSDomains: []string{cfg.TLD},
			ExcludedIPRanges:    excludedAllIPs(),
		},
		"other TLD": {
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{"example"},
			ExcludedIPRanges:            excludedAllIPs(),
		},
		"IPs not excluded": {
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{cfg.TLD},
		},
		"only IPv4 excluded": {
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{cfg.TLD},
			ExcludedIPRanges:            excludedAllIPs()[:1],
		},
		"IPv6 not excluded": {
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{cfg.TLD},
			ExcludedIPRanges:            []*net.IPNet{excludedAllIPs()[0], excludedAllIPs()[0]},
		},
	}
	for name, tmpl := range cases {
		t.Run(name, func(t *testing.T) {
			withTempHome(t)
			writeBrowserRoot(t, cfg, tmpl)
			_, err := LoadOrGenerateBrowser(cfg)
			var constraints *RootConstraintsError
			require.ErrorAs(t, err, &constraints)
			assert.Equal(t, BrowserCertPath(cfg), constraints.Path)
		})
	}
}

func TestBrowserCA_LoadAcceptsRootWithExpectedConstraints(t *testing.T) {
	withTempHome(t)
	writeBrowserRoot(t, identity.Prod, &x509.Certificate{
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{identity.Prod.TLD},
		ExcludedIPRanges:            excludedAllIPs(),
	})
	_, err := LoadOrGenerateBrowser(identity.Prod)
	require.NoError(t, err)
}

func TestCA_LoadRefusesKeyThatDoesNotMatchRoot(t *testing.T) {
	withTempHome(t)
	browserCA(t, identity.Prod)
	guestCA(t, identity.Prod)
	guestKey, err := os.ReadFile(GuestKeyPath(identity.Prod))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(browserDir(identity.Prod), rootKeyFile), guestKey, 0600))

	_, err = LoadOrGenerateBrowser(identity.Prod)
	var mismatch *RootKeyMismatchError
	require.ErrorAs(t, err, &mismatch)
}

// TestCA_RootCertSubject_ScopedByProfile pins that each root's Subject
// derives from cfg, so the system keychain can tell prod and e2e (and
// browser and guest) trust chains apart.
func TestCA_RootCertSubject_ScopedByProfile(t *testing.T) {
	withTempHome(t)
	for _, cfg := range []identity.Config{identity.Prod, identity.E2E} {
		b := browserCA(t, cfg)
		g := guestCA(t, cfg)
		assert.Equal(t, cfg.BrowserCACommonName(), b.rootCert.Subject.CommonName)
		assert.Equal(t, cfg.GuestCACommonName(), g.rootCert.Subject.CommonName)
		assert.Equal(t, []string{cfg.Name}, b.rootCert.Subject.Organization)
		assert.Equal(t, []string{cfg.Name}, g.rootCert.Subject.Organization)
	}
}

func TestCA_RootCertValidity_IsTenYears(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	expected := 10 * 365 * 24 * time.Hour
	actual := ca.rootCert.NotAfter.Sub(ca.rootCert.NotBefore)
	assert.InDelta(t, expected.Hours(), actual.Hours(), 24,
		"root cert lifetime should be ~10 years (mkcert convention)")
}

func TestCA_LeafCache_ReusesSignedCert(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	c1, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "app.test"})
	require.NoError(t, err)
	c2, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "app.test"})
	require.NoError(t, err)
	assert.Same(t, c1, c2)
}

// TestCA_LeafCache_BoundedUnderManyDistinctSNIs: guest-origin listeners
// let guest-originated traffic drive GetCertificate through arbitrary
// SNIs, so the leaf cache must never grow past its cap.
func TestCA_LeafCache_BoundedUnderManyDistinctSNIs(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	for i := 0; i < leafCacheMax*2; i++ {
		_, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: fmt.Sprintf("host-%d.test", i)})
		require.NoError(t, err)

		ca.mu.Lock()
		size := len(ca.cache)
		ca.mu.Unlock()
		require.LessOrEqual(t, size, leafCacheMax, "cache must never exceed its cap")
	}
}

// TestCA_LeafCache_ServesHostAfterUnrelatedEvictions pins that a host
// requested before a wave of evictions is still servable afterward,
// whether it survived eviction or GetCertificate re-signs it.
func TestCA_LeafCache_ServesHostAfterUnrelatedEvictions(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)

	_, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "keep.test"})
	require.NoError(t, err)
	for i := 0; i < leafCacheMax*2; i++ {
		_, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: fmt.Sprintf("churn-%d.test", i)})
		require.NoError(t, err)
	}

	again, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: "keep.test"})
	require.NoError(t, err)
	assert.NoError(t, verifyLeaf(t, ca, again, "keep.test"))
}

// TestCAFilesOnlyNamedInDevmca keeps the CA file layout owned by this
// package: any other code reaching for root.crt/root.key by name would
// silently pick a CA without going through the browser/guest split.
func TestCAFilesOnlyNamedInDevmca(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(repoRoot, "go.mod"))
	require.NoError(t, err, "conformance walk must start at the repo root")
	ownDir := filepath.Join(repoRoot, "internal", "devmca")

	var offenders []string
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != repoRoot && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if path == ownDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, lit := range []string{`"root.crt"`, `"root.key"`} {
			if strings.Contains(string(src), lit) {
				rel, err := filepath.Rel(repoRoot, path)
				if err != nil {
					return err
				}
				offenders = append(offenders, rel+": "+lit)
			}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Empty(t, offenders, "CA file names belong to internal/devmca; use its path functions")
}

// A guest clock trailing the Mac's must still accept a leaf (and its
// root) minted moments ago: guests boot with a clock off by up to a
// second and resync only after devm reports them ready.
func TestCA_FreshCertsVerifyOnAClockBehindTheMac(t *testing.T) {
	withTempHome(t)
	for _, lag := range []time.Duration{time.Second, 4 * time.Minute} {
		for name, ca := range map[string]*CA{
			"browser": browserCA(t, identity.Prod),
			"guest":   guestCA(t, identity.Prod),
		} {
			host := fmt.Sprintf("lag-%d.%s", lag/time.Second, identity.Prod.TLD)
			cert, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: host})
			require.NoError(t, err)
			_, err = cert.Leaf.Verify(x509.VerifyOptions{
				Roots:       rootPool(ca),
				DNSName:     host,
				CurrentTime: time.Now().Add(-lag),
				KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
			assert.NoError(t, err, "%s CA, guest clock %s behind", name, lag)
		}
	}
}

// Serials are random, not a clock reading: two certificates signed in
// the same instant still differ, and each carries well over 64 bits.
func TestCA_SerialsAreRandom(t *testing.T) {
	withTempHome(t)
	ca := browserCA(t, identity.Prod)
	seen := map[string]bool{ca.rootCert.SerialNumber.String(): true}
	for i := range 20 {
		cert, err := ca.signLeaf(fmt.Sprintf("h%d.test", i))
		require.NoError(t, err)
		serial := cert.Leaf.SerialNumber
		assert.False(t, seen[serial.String()], "serial %s repeated", serial)
		seen[serial.String()] = true
		assert.Greater(t, serial.BitLen(), 64, "serial %s", serial)
	}
}
