// Package devmca owns the daemon's two local certificate authorities
// and their on-disk layout under <RuntimeDir>/ca/.
//
// The browser CA is trusted by the Mac's System keychain, so its root
// is name-constrained to cfg.TLD: even a leaked root key cannot mint a
// certificate the Mac would accept for a real site. The guest CA is
// trusted only inside project VMs and is unconstrained, because
// iron-proxy uses it to intercept the guest's HTTPS to real sites.
package devmca

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/identity"
)

const (
	rootLifeYears = 10
	leafDays      = 90

	// notBeforeBackdate starts every certificate's validity this far
	// before it is signed. A guest boots with its clock up to a second
	// off the Mac's (the virtual RTC has whole-second resolution) and
	// only converges on the Mac's clock a minute or more after it is
	// ready; both the certificate's NotBefore and the guest's check have
	// one-second resolution, so a guest even milliseconds behind rejects
	// a leaf signed that second as "not yet valid". Five minutes is
	// cfssl's default backdate, and the amount BIND and kubeadm use.
	notBeforeBackdate = 5 * time.Minute

	// leafCacheMax bounds the leaf-cert cache. Guest-originated traffic
	// can drive GetCertificate through arbitrary SNIs; an unbounded cache
	// would let a guest process grow daemon memory without limit and hold
	// the mutex longer on every handshake. 4096 covers any real project's
	// hostname count while keeping worst-case memory to a few MB.
	leafCacheMax = 4096

	rootCertFile = "root.crt"
	rootKeyFile  = "root.key"
)

// ErrMissingSNI is returned by GetCertificate when the ClientHello
// names no server, so there is no hostname to sign for.
var ErrMissingSNI = errors.New("devmca: TLS ClientHello missing SNI")

// NameNotPermittedError is returned by the browser CA's GetCertificate
// for a host that is not cfg.TLD or a name under it (including an empty
// SNI). The root's name constraints would make such a leaf fail
// verification anyway; refusing up front keeps it out of the cache.
type NameNotPermittedError struct {
	Host string
	TLD  string
}

func (e *NameNotPermittedError) Error() string {
	return fmt.Sprintf("devmca: browser CA refuses to sign %q: not under .%s", e.Host, e.TLD)
}

// RootConstraintsError is returned when a browser root loaded from disk
// does not carry exactly the name constraints generate writes. Such a
// root would let the Mac trust devm for names outside the TLD, so the
// daemon refuses to sign with it.
type RootConstraintsError struct {
	Path   string
	TLD    string
	Reason string
}

func (e *RootConstraintsError) Error() string {
	return fmt.Sprintf("devmca: browser root %s is not constrained to .%s: %s", e.Path, e.TLD, e.Reason)
}

// RootKeyMismatchError is returned when a root key on disk is not the
// private key of the root certificate beside it.
type RootKeyMismatchError struct {
	Dir string
}

func (e *RootKeyMismatchError) Error() string {
	return fmt.Sprintf("devmca: ca %s: %s does not match %s", e.Dir, rootKeyFile, rootCertFile)
}

// excludedAllIPs is every IPv4 and IPv6 address. A DNS-only permit list
// leaves IP SANs unconstrained; excluding every address closes that hole.
func excludedAllIPs() []*net.IPNet {
	return []*net.IPNet{
		{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)},
		{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
	}
}

// CA signs (and caches) leaf certificates off a persisted root. The
// root key never leaves disk except for in-process signing.
type CA struct {
	rootCert *x509.Certificate
	rootKey  crypto.Signer
	rootPEM  []byte

	// permittedTLD is set for the browser CA and nil for the guest CA.
	permittedTLD *string

	mu    sync.Mutex
	cache map[string]*tls.Certificate
}

// LoadOrGenerateBrowser returns the name-constrained browser CA backed
// by <RuntimeDir>/ca/browser/. Generates the root on first call and
// reloads it afterward.
func LoadOrGenerateBrowser(cfg identity.Config) (*CA, error) {
	ca, err := loadOrGenerate(cfg, browserDir(cfg), true)
	if err != nil {
		return nil, err
	}
	tld := cfg.TLD
	ca.permittedTLD = &tld
	return ca, nil
}

// LoadOrGenerateGuest returns the unconstrained guest CA backed by
// <RuntimeDir>/ca/guest/. Generates the root on first call and reloads
// it afterward.
func LoadOrGenerateGuest(cfg identity.Config) (*CA, error) {
	return loadOrGenerate(cfg, guestDir(cfg), false)
}

// BrowserCertPath is the browser root certificate the Mac keychain trusts.
func BrowserCertPath(cfg identity.Config) string {
	return filepath.Join(browserDir(cfg), rootCertFile)
}

// GuestCertPath is the guest root certificate project VMs trust.
func GuestCertPath(cfg identity.Config) string {
	return filepath.Join(guestDir(cfg), rootCertFile)
}

// GuestKeyPath is the guest root key iron-proxy signs intercepted leaves with.
func GuestKeyPath(cfg identity.Config) string {
	return filepath.Join(guestDir(cfg), rootKeyFile)
}

func browserDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "ca", "browser")
}

func guestDir(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), "ca", "guest")
}

func loadOrGenerate(cfg identity.Config, dir string, constrain bool) (*CA, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create ca dir %s: %w", dir, err)
	}
	certPEM, err := os.ReadFile(filepath.Join(dir, rootCertFile))
	if errors.Is(err, fs.ErrNotExist) {
		return generate(cfg, dir, constrain)
	}
	if err != nil {
		return nil, fmt.Errorf("read ca root %s: %w", dir, err)
	}
	ca, err := load(dir, certPEM)
	if err != nil {
		return nil, err
	}
	if constrain {
		if err := checkBrowserConstraints(ca.rootCert, cfg.TLD, filepath.Join(dir, rootCertFile)); err != nil {
			return nil, err
		}
	}
	return ca, nil
}

// checkBrowserConstraints asserts cert carries exactly the constraints
// generate writes for a browser root.
func checkBrowserConstraints(cert *x509.Certificate, tld, path string) error {
	fail := func(format string, args ...any) error {
		return &RootConstraintsError{Path: path, TLD: tld, Reason: fmt.Sprintf(format, args...)}
	}
	if !cert.PermittedDNSDomainsCritical {
		return fail("name constraints extension missing or not critical")
	}
	if len(cert.PermittedDNSDomains) != 1 || cert.PermittedDNSDomains[0] != tld {
		return fail("permitted DNS domains %q, want [%q]", cert.PermittedDNSDomains, tld)
	}
	want := excludedAllIPs()
	got := cert.ExcludedIPRanges
	if len(got) != len(want) {
		return fail("excluded IP ranges %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i].String() {
			return fail("excluded IP ranges %v, want %v", got, want)
		}
	}
	return nil
}

func load(dir string, certPEM []byte) (*CA, error) {
	keyPEM, err := os.ReadFile(filepath.Join(dir, rootKeyFile))
	if err != nil {
		return nil, fmt.Errorf("read ca key %s: %w", dir, err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, fmt.Errorf("ca %s: %s has no PEM block", dir, rootCertFile)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca %s: parse root cert: %w", dir, err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, fmt.Errorf("ca %s: %s has no PEM block", dir, rootKeyFile)
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ca %s: parse root key: %w", dir, err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, &RootKeyMismatchError{Dir: dir}
	}
	return newCA(cert, key, certPEM), nil
}

func generate(cfg identity.Config, dir string, constrain bool) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ca key: %w", err)
	}
	cn := cfg.GuestCACommonName()
	if constrain {
		cn = cfg.BrowserCACommonName()
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   cn,
			Organization: []string{cfg.Name},
		},
		NotBefore:             now.Add(-notBeforeBackdate),
		NotAfter:              now.Add(rootLifeYears * 365 * 24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
	}
	if constrain {
		tmpl.PermittedDNSDomainsCritical = true
		tmpl.PermittedDNSDomains = []string{cfg.TLD}
		tmpl.ExcludedIPRanges = excludedAllIPs()
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create ca cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("re-parse ca cert: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal ca key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	// Key first: a crash between the two writes leaves no root.crt, so
	// the next start regenerates instead of failing on a missing key.
	if err := os.WriteFile(filepath.Join(dir, rootKeyFile), keyPEM, 0600); err != nil {
		return nil, fmt.Errorf("write %s: %w", rootKeyFile, err)
	}
	if err := os.WriteFile(filepath.Join(dir, rootCertFile), certPEM, 0644); err != nil {
		return nil, fmt.Errorf("write %s: %w", rootCertFile, err)
	}
	return newCA(cert, key, certPEM), nil
}

func newCA(cert *x509.Certificate, key crypto.Signer, certPEM []byte) *CA {
	return &CA{
		rootCert: cert,
		rootKey:  key,
		rootPEM:  certPEM,
		cache:    make(map[string]*tls.Certificate),
	}
}

// RootPEM returns the PEM-encoded root certificate.
func (c *CA) RootPEM() []byte { return c.rootPEM }

// GetCertificate is the tls.Config callback. Signs (and caches) a leaf
// for the SNI the client requested.
func (c *CA) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := hello.ServerName
	if c.permittedTLD != nil && !underTLD(name, *c.permittedTLD) {
		return nil, &NameNotPermittedError{Host: name, TLD: *c.permittedTLD}
	}
	if name == "" {
		return nil, ErrMissingSNI
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cert, ok := c.cache[name]; ok {
		// Re-sign a leaf within 7 days of expiry so a long-running
		// daemon never serves an expired cert.
		if time.Until(cert.Leaf.NotAfter) > 7*24*time.Hour {
			return cert, nil
		}
		delete(c.cache, name)
	}
	cert, err := c.signLeaf(name)
	if err != nil {
		return nil, err
	}
	if len(c.cache) >= leafCacheMax {
		// Go's randomized map iteration makes this a cheap random
		// eviction. The cache exists to avoid re-signing per handshake,
		// not to guarantee a hit rate under adversarial SNI churn.
		for k := range c.cache {
			delete(c.cache, k)
			break
		}
	}
	c.cache[name] = cert
	return cert, nil
}

// underTLD matches the way x509 name constraints do: the TLD itself or
// any name ending in "."+tld, case-insensitively.
func underTLD(host, tld string) bool {
	h := strings.ToLower(host)
	t := strings.ToLower(tld)
	return h == t || strings.HasSuffix(h, "."+t)
}

// newSerial returns a random 128-bit certificate serial. Serials must
// not repeat under one issuer (NSS refuses a reused issuer and serial),
// and the CA/B baseline asks for at least 64 random bits.
func newSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	return serial, nil
}

func (c *CA) signLeaf(host string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    now.Add(-notBeforeBackdate),
		NotAfter:     now.AddDate(0, 0, leafDays),
		DNSNames:     []string{host},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.rootCert, &key.PublicKey, c.rootKey)
	if err != nil {
		return nil, fmt.Errorf("sign leaf cert for %s: %w", host, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("re-parse leaf cert for %s: %w", host, err)
	}
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        parsed,
	}, nil
}
