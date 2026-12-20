package installer

import (
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// TestCommands_NamesLaunchdAndTheInstallScriptInvoke pins the command
// names that callers outside the CLI's own help invoke by string:
// launchd runs `serve`, the install and uninstall scripts run
// `_kardianos install`, `uninstall` and `bootstrap-helper`, and
// `service start|stop|restart` re-runs the binary as `sudo devm
// _kardianos <verb>`. Renaming one breaks an installed daemon, not a
// compile.
func TestCommands_NamesLaunchdAndTheInstallScriptInvoke(t *testing.T) {
	byName := map[string]*cobra.Command{}
	for _, c := range Commands(identity.Prod, wire.Build{}) {
		byName[c.Name()] = c
	}
	require.ElementsMatch(t,
		[]string{"serve", "install", "uninstall", "upgrade", "service", "_kardianos"},
		keys(byName))

	require.ElementsMatch(t,
		[]string{"status", "start", "stop", "restart"},
		subNames(byName["service"]))
	require.ElementsMatch(t,
		[]string{"install", "uninstall", "start", "stop", "restart", "bootstrap-helper"},
		subNames(byName["_kardianos"]))

	require.True(t, byName["serve"].Hidden, "serve is for launchd, not the user")
	require.True(t, byName["_kardianos"].Hidden, "_kardianos is for the install script, not the user")
}

func keys(m map[string]*cobra.Command) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func subNames(c *cobra.Command) []string {
	var out []string
	for _, sub := range c.Commands() {
		out = append(out, sub.Name())
	}
	return out
}
