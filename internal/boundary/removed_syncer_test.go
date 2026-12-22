package boundary

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// allowedMutagenLines are the only lines that may name Mutagen, by
// file: host.proto reserves the removed status field's name, and the
// generated host.pb.go carries that name in its descriptor.
var allowedMutagenLines = map[string]func(line string) bool{
	"internal/hostapi/proto/devm/host/v1/host.proto": func(line string) bool {
		return strings.TrimSpace(line) == `reserved "mutagen_health";`
	},
	"internal/hostapi/hostv1/host.pb.go": func(line string) bool {
		return strings.Contains(line, "mutagen_health")
	},
}

// TestNoMutagenAnywhere fails on any case-insensitive mention of
// Mutagen, the file syncer devm no longer uses, in the code and build:
// every .go file in the tree, every file under internal/scripts/ and
// scripts/, the Markdown that ships (README.md, recipes/, the skills),
// host.proto, the justfile, .goreleaser.yaml, .gitignore and go.mod,
// apart from allowedMutagenLines and this file, which names it.
// Out of scope: docs/ (frozen specs and plans, and the TODO's upgrade
// steps) and the e2e Python suite; hidden directories and node_modules
// hold no devm source.
func TestNoMutagenAnywhere(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	hits, err := mutagenMentions(root)
	require.NoError(t, err)
	if len(hits) > 0 {
		t.Fatalf("Mutagen is still mentioned in %d lines:\n%s", len(hits), strings.Join(hits, "\n"))
	}
}

// mutagenMentions lists, as path:line: text, every line under root the
// test scans that names Mutagen and is not allowed.
func mutagenMentions(root string) ([]string, error) {
	files := []string{"justfile", ".goreleaser.yaml", ".gitignore", "go.mod", "README.md", "internal/hostapi/proto/devm/host/v1/host.proto"}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if rel == "docs" || name == "node_modules" || (rel != "." && strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		whole := strings.HasPrefix(rel, "internal/scripts/") || strings.HasPrefix(rel, "scripts/")
		shippedDoc := strings.HasSuffix(rel, ".md") && (strings.HasPrefix(rel, "recipes/") || strings.HasPrefix(rel, "internal/skills/"))
		if (whole || shippedDoc || strings.HasSuffix(rel, ".go")) && rel != "internal/boundary/removed_syncer_test.go" {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var hits []string
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return nil, err
		}
		allowed := allowedMutagenLines[rel]
		for i, line := range strings.Split(string(data), "\n") {
			if !strings.Contains(strings.ToLower(line), "mutagen") || (allowed != nil && allowed(line)) {
				continue
			}
			hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, i+1, strings.TrimSpace(line)))
		}
	}
	return hits, nil
}
