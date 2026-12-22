package schema_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/mdubb86/devm/internal/schema"
)

// e2e test_228 refuses each reserved project name by hand; its RESERVED
// list must be exactly ReservedProjectIDs, or a name added here goes
// untested end to end.
func TestE2EReservedProjectIDsMatch(t *testing.T) {
	path := filepath.Join("..", "..", "e2e", "test_228_projectID_reserved_name.py")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	list := regexp.MustCompile(`(?m)^RESERVED = \[([^\]]*)\]$`).FindSubmatch(data)
	if list == nil {
		t.Fatalf("%s has no one-line `RESERVED = [...]` list", path)
	}
	var e2e []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(list[1], -1) {
		e2e = append(e2e, string(m[1]))
	}
	slices.Sort(e2e)

	var goIDs []string
	for id := range schema.ReservedProjectIDs {
		goIDs = append(goIDs, id)
	}
	slices.Sort(goIDs)

	if !slices.Equal(e2e, goIDs) {
		t.Errorf("RESERVED in %s is %v but schema.ReservedProjectIDs is %v: update the e2e list to match the Go map", path, e2e, goIDs)
	}
}
