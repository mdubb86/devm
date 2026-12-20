package softnet

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/mod/modfile"
)

// The tart contract fixture builds its own softnet against gvisor-tap-vsock
// and gvisor; it only proves anything about production if both modules
// resolve the same versions.
func TestContractFixtureMatchesProductionVersions(t *testing.T) {
	prod := requiredVersions(t, filepath.Join("..", "..", "go.mod"))
	fixture := requiredVersions(t, filepath.Join("..", "..", "e2e", "contract", "softnet", "go.mod"))

	for _, mod := range []string{"github.com/containers/gvisor-tap-vsock", "gvisor.dev/gvisor"} {
		p, ok := prod[mod]
		if !ok {
			t.Fatalf("root go.mod does not require %s", mod)
		}
		f, ok := fixture[mod]
		if !ok {
			t.Fatalf("e2e/contract/softnet/go.mod does not require %s", mod)
		}
		if p != f {
			t.Errorf("%s: root go.mod has %s, e2e/contract/softnet/go.mod has %s", mod, p, f)
		}
	}
}

func requiredVersions(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	f, err := modfile.Parse(path, data, nil)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	versions := make(map[string]string, len(f.Require))
	for _, r := range f.Require {
		versions[r.Mod.Path] = r.Mod.Version
	}
	return versions
}
