package host

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/shellquote"
)

// CloneRequest describes a fresh, in-guest git clone: where to fetch
// from, which secret to authenticate with, where in the guest the
// clone should land, and where the guest keeps iron-proxy's MITM root
// cert, which git must trust to clone through the sandboxed egress path.
type CloneRequest struct {
	URL             string
	SecretName      string
	GuestTargetPath string
	GuestCACertPath string
}

// CloneRepoInGuest runs `git clone` inside the guest as the devm user,
// routed through iron-proxy so the secret named by req.SecretName is
// substituted onto the wire without this process ever holding its
// plaintext value. The __DEVM_SECRET_<name>__ placeholder is injected
// via a Basic-auth http.extraheader; iron-proxy decodes it, swaps in
// the resolved secret, and re-encodes before forwarding upstream.
//
// GuestCACertPath must name the guest's trust store entry for
// iron-proxy's MITM root cert. softnet sends the guest's :443 traffic
// to iron-proxy, which presents leaf certs signed by that root; without
// it git rejects the TLS handshake and every clone fails closed.
//
// Fails loud: a transport error or nonzero exit returns an error that
// names the git-clone step and carries stderr.
func CloneRepoInGuest(exec RunScript, req CloneRequest) error {
	// Guest egress is transparently routed through iron-proxy by softnet
	// (:80 → ft.HTTP, :443 → ft.HTTPS under PolicyForwarding), so git just
	// clones normally — no HTTP_PROXY/HTTPS_PROXY. When a secret is
	// configured, iron-proxy sees the http.extraheader with the placeholder
	// token and substitutes the resolved secret on the wire. GIT_SSL_CAINFO
	// points at iron-proxy's MITM root cert so git trusts the intercepted
	// TLS handshake.
	//
	// When SecretName is empty (public repo, no auth needed), the
	// extraheader is omitted entirely — sending a well-formed Basic auth
	// header with a bogus token makes hosts like github.com reject the
	// clone even for public reads.
	var configOpts string
	if req.SecretName != "" {
		authRaw := "x-access-token:" + tokenPlaceholderFor(req.SecretName)
		authB64 := base64.StdEncoding.EncodeToString([]byte(authRaw))
		extraHeader := "Authorization: Basic " + authB64
		configOpts = "-c " + shellquote.Quote("http.extraheader="+extraHeader) + " "
	}
	script := fmt.Sprintf(`sudo -u devm bash -c %s`, shellquote.Quote(fmt.Sprintf(`set -e
export GIT_SSL_CAINFO=%s
git clone --quiet %s%s %s
`,
		req.GuestCACertPath,
		configOpts,
		shellquote.Quote(req.URL),
		shellquote.Quote(req.GuestTargetPath),
	)))

	stdout, stderr, exitCode, err := exec(script)
	if err != nil {
		return fmt.Errorf("mutagen cold start: git clone %s: %w", req.URL, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("mutagen cold start: git clone %s: exit %d: %s",
			req.URL, exitCode, strings.TrimSpace(stderr+stdout))
	}
	return nil
}

// tokenPlaceholderFor returns the __DEVM_SECRET_<name>__ placeholder
// iron-proxy's secrets transform substitutes on the wire.
func tokenPlaceholderFor(secretName string) string {
	return "__DEVM_SECRET_" + secretName + "__"
}
