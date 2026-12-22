package host

import (
	"path/filepath"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/stretchr/testify/assert"
)

func TestProjectRuntimeDir_Path(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	cfg := identity.Config{Name: "devm-test"}
	got := projectRuntimeDir(cfg, "myproj")
	assert.Equal(t,
		filepath.Join(tmp, "Library", "Application Support", "devm-test", "myproj"),
		got)
}
