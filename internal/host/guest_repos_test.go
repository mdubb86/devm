package host

import (
	"context"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A live reconcile sets a re-approved origin with start's code.
func TestGuestRepos_SetOriginDoesWhatAStartDoes(t *testing.T) {
	var scripts []string
	exec := guestexec.RunScript(func(script string) (string, string, int, error) {
		scripts = append(scripts, script)
		return "", "", 0, nil
	})
	require.NoError(t, guestRepos{}.SetOrigin(context.Background(), exec, "other", "/home/devm/other", "https://github.com/me/other.git"))
	require.Len(t, scripts, 1)
	assert.True(t, strings.Contains(scripts[0], "remote set-url origin") && strings.Contains(scripts[0], "https://github.com/me/other.git"))
}
