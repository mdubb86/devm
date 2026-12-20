package tart

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The Python e2e helpers retry on the same tart-guest-agent transport
// flakes as IsTransportInactive; the two lists must not drift.
func TestTransportFlakeMarkersMatchPythonHelper(t *testing.T) {
	path := filepath.Join("..", "..", "..", "e2e", "helpers", "tart.py")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	block := regexp.MustCompile(`(?s)\n_TRANSPORT_FLAKE_MARKERS = \((.*?)\n\)`).FindSubmatch(src)
	if block == nil {
		t.Fatalf("%s: _TRANSPORT_FLAKE_MARKERS tuple not found", path)
	}
	entry := regexp.MustCompile(`^"([^"\\]*)",$`)
	var py []string
	for _, line := range strings.Split(string(block[1]), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := entry.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("%s: _TRANSPORT_FLAKE_MARKERS line %q is not a plain double-quoted string entry", path, line)
		}
		py = append(py, m[1])
	}
	if len(py) == 0 {
		t.Fatalf("%s: _TRANSPORT_FLAKE_MARKERS has no string entries", path)
	}

	goMarkers := slices.Clone(transportFlakeMarkers)
	slices.Sort(goMarkers)
	slices.Sort(py)
	if !slices.Equal(goMarkers, py) {
		t.Fatalf("transport flake markers differ:\n  Go (tart.go transportFlakeMarkers): %q\n  Python (%s _TRANSPORT_FLAKE_MARKERS): %q", goMarkers, path, py)
	}
}
