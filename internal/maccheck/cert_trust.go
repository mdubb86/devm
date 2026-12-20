// Package maccheck checks the Mac-side setup devm relies on: the
// browser CA in the System Keychain, the resolver file, and that
// *.<TLD> names resolve.
package maccheck

import (
	"fmt"
	"os/exec"

	"github.com/mdubb86/devm/internal/identity"
)

// SystemKeychain is exported so internal/installer/service.go can
// build the consolidated install/uninstall shell scripts. The
// sudo-bearing `security add-trusted-cert` / `delete-certificate`
// invocations live in internal/installer/service.go directly so they
// share a single sudo session with the DNS resolver setup.
const SystemKeychain = "/Library/Keychains/System.keychain"

// CheckCATrusted returns true if a cert with cfg.BrowserCACommonName() is
// present in the System Keychain. False with nil err means "not
// present"; a non-nil err means the `security` command failed.
//
// Reading the System Keychain doesn't require sudo — it's
// world-readable.
func CheckCATrusted(cfg identity.Config) (bool, error) {
	cmd := exec.Command("security", "find-certificate",
		"-c", cfg.BrowserCACommonName(), SystemKeychain)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	// Exit code 44 (kSecItemNotFound) is the normal "not present"
	// case; treat as a clean false.
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 44 {
		return false, nil
	}
	return false, fmt.Errorf("security find-certificate: %w (output: %s)",
		err, string(out))
}
