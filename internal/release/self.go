package release

import (
	"os"
	"path/filepath"
)

// SelfPath returns os.Executable() with symlinks resolved.
// Compared client-side to daemon.BinaryPath (also resolved) to detect
// "rebuild in place" drift: same on-disk file, different fingerprint
// (== new bytes). Returns "" on any error — callers treat missing as
// "unknown, don't auto-heal".
func SelfPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	return real
}
