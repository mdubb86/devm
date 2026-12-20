package host

import (
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
)

// errNoAppliedConfig is loadGuestGates's error when the project has no
// applied-config record: it was never started on this daemon.
var errNoAppliedConfig = errors.New("no applied config is recorded for this project")

// loadGuestGates returns the config applied to projectName's sandbox
// (GuestFacingConfig: the config a start is provisioning, else the
// provisioned baseline that starts and reconciles promote) so a
// guest-request handler can check its guest: gate. The working-copy
// devm.yaml is never read: the guest can rewrite it through the config
// sync, and a gate change takes effect only once it is approved and
// applied. The gates fail closed: a missing or unreadable record is an
// error, and the caller refuses the request.
func loadGuestGates(cfg identity.Config, projectName string) (schema.Config, error) {
	applied, err := GuestFacingConfig(cfg, projectName)
	if err != nil {
		return schema.Config{}, err
	}
	if applied == nil {
		return schema.Config{}, errNoAppliedConfig
	}
	return *applied, nil
}

// guestGateUnreadableMsg is the refusal the guest sees when gate's
// applied config could not be loaded.
func guestGateUnreadableMsg(gate string, err error) string {
	return fmt.Sprintf("%s: refused — the Mac side cannot read the applied config to check guest.%s (%v); run `devm reconcile` (or `devm start`) on the Mac and retry",
		gate, gate, err)
}
