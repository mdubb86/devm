package host

import (
	"testing"

	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRejectReservedHostname pins the reserved-hostname rule `devm
// validate` and the start enforce.
func TestRejectReservedHostname(t *testing.T) {
	t.Run("declared hostname matches the reserved name — rejected", func(t *testing.T) {
		pcfg := schema.Config{
			Project: schema.Project{Name: "myproj"},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"fileserver": {Port: 9999, Hostname: "files.myproj.test"},
			}),
		}
		err := RejectReservedHostname(pcfg, "test")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "files.myproj.test")
		assert.Contains(t, err.Error(), "reserved")
		assert.Contains(t, err.Error(), "fileserver", "error should name the offending service")
	})

	t.Run("user-owned domain starting with files. is not reserved", func(t *testing.T) {
		pcfg := schema.Config{
			Project: schema.Project{Name: "myproj"},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"web": {Port: 3000, Hostname: "files.mysite.com"},
			}),
		}
		assert.NoError(t, RejectReservedHostname(pcfg, "test"))
	})

	t.Run("no services — accepted", func(t *testing.T) {
		pcfg := schema.Config{Project: schema.Project{Name: "myproj"}}
		assert.NoError(t, RejectReservedHostname(pcfg, "test"))
	})

	t.Run("declared hostname matches the reserved preview name — rejected", func(t *testing.T) {
		pcfg := schema.Config{
			Project: schema.Project{Name: "myproj"},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"previewer": {Port: 9999, Hostname: "preview.myproj.test"},
			}),
		}
		err := RejectReservedHostname(pcfg, "test")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "preview.myproj.test")
		assert.Contains(t, err.Error(), "reserved for devm's bundled preview server")
		assert.Contains(t, err.Error(), "previewer")
	})

	t.Run("user-owned domain starting with preview. is not reserved", func(t *testing.T) {
		pcfg := schema.Config{
			Project: schema.Project{Name: "myproj"},
			Services: schema.OrderedMapOf(map[string]schema.Service{
				"web": {Port: 3000, Hostname: "preview.mysite.com"},
			}),
		}
		assert.NoError(t, RejectReservedHostname(pcfg, "test"))
	})
}
