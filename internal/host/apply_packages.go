package host

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
)

// PackagesApplier is the daemon-internal contract for converging apt
// packages on a running VM. Reconcile tests fake it.
type PackagesApplier interface {
	ApplyPackages(ctx context.Context, projectID string, snapCfg schema.Config, macCwd string, adds, removes []string) error
}

// realPackagesApplier is the production impl, wired by host_runner.go.
type realPackagesApplier struct {
	tr *tart.Tart

	// execScript is the test-injection seam for running the apt
	// converge script inside the guest. nil defaults to the
	// tart-backed implementation (tartExecScript). Same seam style as
	// spawnIronProxyFn.
	execScript func(ctx context.Context, vmName, script string) (int, string, error)
}

var _ PackagesApplier = (*realPackagesApplier)(nil)

// aptEgressHintSignature is the substring apt-get's own stderr carries
// when a mirror fetch is blocked by devm's egress policy — apt reports
// the self-describing 403 devm's PolicyAuthority hands back verbatim
// (see policyauthority.go). Checking for it lets the hint attach only
// when it's actually the likely cause, without devm inspecting the
// script's traffic itself.
const aptEgressHintSignature = "403"

// aptEgressHint is appended to a converge failure whose stderr carries
// aptEgressHintSignature, naming both fixes.
const aptEgressHint = "apt egress may be blocked by network.allow — add deb.debian.org and security.debian.org, or open a `devm passthrough` window and re-run (see devm denials)"

// aptConvergeTimeout is the host's bound on a live apt converge, past
// which the tart exec is killed: the guest is not trusted to return, and
// the project's lock is held while the host waits. Thirty minutes fits a
// large install on a slow mirror. A var so a test can shorten it.
var aptConvergeTimeout = 30 * time.Minute

// ApplyPackages converges the guest's apt package set by execing the
// converge script under the project's CURRENT egress policy — no
// allowlist widening, no restore. Egress policy is exactly what the
// user wrote in network.allow; if the Debian mirrors aren't in it, apt
// fails with devm's self-describing 403s and this call fails loud with
// a hint naming both fixes (`devm denials` shows the blocked mirrors).
//
// Caller contract: ApplyPackages does not acquire the project lock
// itself. The caller (a reconcile, via
// locks.Lock(projectID)) must hold it for the entire call.
func (a *realPackagesApplier) ApplyPackages(ctx context.Context, projectID string, snapCfg schema.Config, macCwd string, adds, removes []string) error {
	body := render.AptConvergeScript(adds, removes)
	if body == "" {
		return nil
	}
	// AptConvergeScript's body calls `apt_run`, which is a bash function
	// defined by AptRetryHelper. In the warm-restart converge path the
	// helper is emitted once at the top of RenderProvisionUserScript
	// (which then embeds the converge body). This live-reconcile path
	// pipes the body straight to `bash -e -o pipefail` with nothing
	// else, so the helper has to be prepended here — otherwise
	// `apt_run` is command-not-found and every live packages: diff exits
	// 127 mid-stream.
	script := render.AptRetryHelper() + body

	execCtx, cancel := context.WithTimeout(ctx, aptConvergeTimeout)
	defer cancel()
	exitCode, stderr, err := a.exec()(execCtx, projectID, script)
	if err != nil {
		return fmt.Errorf("apply packages: %w", err)
	}
	if exitCode != 0 {
		// A killed exec reports exit -1 with no reason; the context
		// says whether the deadline or the caller ended it.
		if err := execCtx.Err(); err != nil {
			return fmt.Errorf("apply packages: %w", err)
		}
		err := fmt.Errorf("apply packages: apt exit %d: %s", exitCode, stderr)
		if strings.Contains(stderr, aptEgressHintSignature) {
			err = fmt.Errorf("%w — %s", err, aptEgressHint)
		}
		return err
	}
	return nil
}

// exec returns execScript, defaulting to the tart-backed implementation.
func (a *realPackagesApplier) exec() func(ctx context.Context, vmName, script string) (int, string, error) {
	if a.execScript != nil {
		return a.execScript
	}
	return a.tartExecScript
}

// tartExecScript is the production execScript: pipes script over `tart
// exec -i` as a bash script, capturing exit code and stderr; an
// output past tart.ExecOutputLimit is the error.
func (a *realPackagesApplier) tartExecScript(ctx context.Context, vmName, script string) (int, string, error) {
	r := a.tr.ExecStdin(ctx, vmName, strings.NewReader(script), []string{"bash", "-e", "-o", "pipefail"})
	return r.ExitCode, r.Stderr, r.Err
}
