package host

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/guestexec"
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
func CloneRepoInGuest(exec guestexec.RunScript, req CloneRequest) error {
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
		return fmt.Errorf("git clone %s: %w", req.URL, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("git clone %s: exit %d: %s",
			req.URL, exitCode, strings.TrimSpace(stderr+stdout))
	}
	return nil
}

// cloneRepoInGuestFn is the test seam for CloneRepoInGuest — production
// always dispatches to CloneRepoInGuest itself.
var cloneRepoInGuestFn = CloneRepoInGuest

// cloneRepoIfEmpty clones repo e into its guest directory when that is
// empty, and otherwise, once it has checked that what is there is a
// checkout, sets its origin when applied says it is stale.
func cloneRepoIfEmpty(ctx context.Context, exec guestexec.RunScript, e *RepoEntity, applied *AppliedRepos, guestCACertPath string) error {
	empty, err := guestDirEmpty(ctx, exec, e.GuestPath)
	if err != nil {
		return err
	}
	if !empty {
		if err := requireGuestCheckout(ctx, exec, e); err != nil {
			return err
		}
		if !applied.originStale(e) {
			return nil
		}
		return setOriginInGuest(ctx, exec, e)
	}
	return cloneRepoInGuestFn(exec, CloneRequest{
		URL:             e.URL,
		SecretName:      e.Secret,
		GuestTargetPath: e.GuestPath,
		GuestCACertPath: guestCACertPath,
	})
}

// guestDirEmpty reports whether the guest directory at path has no
// entries. A path that is missing or unreadable is an error.
func guestDirEmpty(ctx context.Context, exec guestexec.RunScript, path string) (bool, error) {
	stdout, stderr, exitCode, err := runGuestBounded(ctx, exec,
		fmt.Sprintf("find %s -mindepth 1 -maxdepth 1 -print -quit\n", shellquote.Quote(path)))
	if err != nil {
		return false, fmt.Errorf("check whether %s is empty: %w", path, err)
	}
	if exitCode != 0 {
		return false, fmt.Errorf("check whether %s is empty: exit %d: %s", path, exitCode, strings.TrimSpace(stderr))
	}
	return stdout == "", nil
}

// requireGuestCheckout fails unless repo e's guest directory, which is
// not empty, is the top of a git work tree with a commit checked out. A
// first clone killed before git could clean up (SIGKILL, a crashed VM)
// leaves files with no .git, or a .git whose HEAD names no commit yet:
// devm never clones over files, and the error says how to start the
// repo over. git refusing to read the checkout at all (dubious
// ownership, a .git file pointing elsewhere, no git) is not that: the
// error carries git's own words. Nothing is deleted.
func requireGuestCheckout(ctx context.Context, exec guestexec.RunScript, e *RepoEntity) error {
	p := shellquote.Quote(e.GuestPath)
	script := fmt.Sprintf(`if [ ! -e %s/.git ] && [ ! -L %s/.git ]; then echo nogit; exit 0; fi
top=$(sudo -u devm git -C %s rev-parse --show-toplevel 2>&1) || { printf '%%s\n' "$top" >&2; exit 2; }
if [ "$top" != %s ]; then printf 'its git work tree is %%s\n' "$top" >&2; exit 2; fi
if ! sudo -u devm git -C %s rev-parse -q --verify 'HEAD^{commit}' >/dev/null; then echo partial; exit 0; fi
echo checkout
`, p, p, p, p, p)
	stdout, stderr, exitCode, err := runGuestBounded(ctx, exec, script)
	if err != nil {
		return fmt.Errorf("check that %s holds a checkout: %w", e.GuestPath, err)
	}
	if exitCode == 2 {
		return fmt.Errorf("git cannot read the checkout in %s: %s; devm changed nothing there", e.GuestPath, strings.TrimSpace(stderr))
	}
	if exitCode != 0 {
		return fmt.Errorf("check that %s holds a checkout: exit %d: %s", e.GuestPath, exitCode, strings.TrimSpace(stderr))
	}
	startOver := fmt.Sprintf("To clone it again, delete its image: remove repos.%s from devm.yaml, run `devm approve` and `devm volume rm %s`, then put the entry back and run `devm approve` and `devm start`",
		e.Name, e.Name)
	switch strings.TrimSpace(stdout) {
	case "checkout":
		return nil
	case "nogit":
		return fmt.Errorf("%s holds files but no .git (a first clone cut short leaves this); devm won't clone over them. %s", e.GuestPath, startOver)
	case "partial":
		return fmt.Errorf("%s holds a .git with no commit checked out (a first clone cut short leaves this); devm won't clone over it. %s", e.GuestPath, startOver)
	}
	return fmt.Errorf("check that %s holds a checkout: unexpected answer %q", e.GuestPath, stdout)
}

// tokenPlaceholderFor returns the __DEVM_SECRET_<name>__ placeholder
// iron-proxy's secrets transform substitutes on the wire.
func tokenPlaceholderFor(secretName string) string {
	return "__DEVM_SECRET_" + secretName + "__"
}
