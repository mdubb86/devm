package installer

import (
	"fmt"

	"github.com/mdubb86/devm/internal/helper/helperwire"
	"github.com/mdubb86/devm/internal/identity"
)

// helperPlistContent renders the helper's LaunchDaemon plist.
// programPath is the resolved devm-helper binary (sibling of the devm
// CLI binary — no system-path copy). The helper runs as root (needed
// to bind privileged loopback aliases on behalf of unprivileged project
// VMs — see internal/helper), so it's installed as a system
// LaunchDaemon alongside the main devm service, not embedded in its
// Sockets block. Its log store and launchd's output files are under
// cfg.HelperLogRoot, which the install script creates.
//
// Every identity-derived value (Label, GroupName, log paths) comes
// from cfg so prod and e2e installs never collide: distinct labels,
// distinct log files, distinct socket-gating group.
func helperPlistContent(cfg identity.Config, programPath string) string {
	label := cfg.LaunchdLabelHelper()
	logOut, logErr := cfg.HelperLaunchdLogs()
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple Computer//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>--%s</string>
        <string>%s</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>GroupName</key>
    <string>%s</string>
    <key>StandardOutPath</key>
    <string>%s</string>
    <key>StandardErrorPath</key>
    <string>%s</string>
</dict>
</plist>
`, label, programPath, helperwire.LogStoreFlag, cfg.HelperLogStoreDir(), cfg.GroupName(), logOut, logErr)
}
