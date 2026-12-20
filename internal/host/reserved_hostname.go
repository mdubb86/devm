package host

import (
	"fmt"

	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
)

// RejectReservedHostname returns a loud error if any service in cfg
// declares a reserved hostname: files.<project>.<tld> (owned by devm's
// bundled filestash service, see route.ReservedFilestash) or
// preview.<project>.<tld> (owned by the devm preview server, see
// route.ReservedPreview). `devm validate` and the start both check it,
// so the rule holds whether or not a VM is involved.
func RejectReservedHostname(cfg schema.Config, tld string) error {
	for name, svc := range cfg.Services.Entries {
		if svc.Hostname != "" && route.IsReservedFilesHostname(svc.Hostname, cfg.Project.Name, tld) {
			return fmt.Errorf("service %q: %w", name, route.FormatReservedFilesCollisionError(svc.Hostname))
		}
		if svc.Hostname != "" && route.IsReservedPreviewHostname(svc.Hostname, cfg.Project.Name, tld) {
			return fmt.Errorf("service %q: %w", name, route.FormatReservedPreviewCollisionError(svc.Hostname))
		}
	}
	return nil
}
