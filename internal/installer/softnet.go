package installer

import (
	"os"
	"path/filepath"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/softnet"
)

// RunSoftnetIfInvoked runs softnet mode for cfg and exits when this
// process was exec'd as `softnet` (tart resolves a `softnet`-named
// symlink to the devm binary on $PATH); argv0 is os.Args[0]. It returns
// otherwise.
func RunSoftnetIfInvoked(cfg identity.Config, argv0 string) {
	if filepath.Base(argv0) != "softnet" {
		return
	}
	if err := softnet.Run(cfg, os.Args[1:]); err != nil {
		// stderr, non-zero — the daemon/test reads the exit code.
		os.Stderr.WriteString("softnet: " + err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}
