package host_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestMutagenCLIConstructionGoesThroughFactory scans every non-test .go
// file under devm's repo root for direct `&mutagen.CLI{` constructions
// and fails if any live outside host.NewMutagenCLI itself.
//
// Why this exists: the daemon DaemonStart starts inherits its env,
// and a daemon started without MUTAGEN_SSH_PATH has an SSH transport
// that falls through to the system ssh client, so every later sync
// create fails on hostname resolution because the guest is only
// reachable via the tart-mutagen-ssh shim. Every other command must
// reach this identity's daemon and never start one.
//
// NewMutagenCLI centralizes the env + data dir + exec setup; this test
// keeps any new caller from bypassing it.
func TestMutagenCLIConstructionGoesThroughFactory(t *testing.T) {
	root := repoRootFromCWD(t)
	// Both pointer form (&mutagen.CLI{...}) and value form (mutagen.CLI{...})
	// bypass the factory equivalently — methods on *CLI are callable on
	// any addressable value. The regex accepts optional whitespace after
	// CLI so future gofmt tweaks don't break it.
	pattern := regexp.MustCompile(`(?:^|[^\w])mutagen\.CLI\s*\{`)

	// The one authorized site — the factory itself.
	authorized := map[string]bool{
		filepath.Join(root, "internal", "host", "mutagen.go"): true,
	}

	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// Skip vendored/cache directories that aren't ours to police.
			base := info.Name()
			if base == ".git" || base == "vendor" || base == "node_modules" ||
				base == ".claude" || base == ".superpowers" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !pattern.Match(body) {
			return nil
		}
		if authorized[path] {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		offenders = append(offenders, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(offenders) > 0 {
		t.Fatalf(
			"direct `mutagen.CLI{...}` construction (pointer or value form) found in %d file(s): %v — "+
				"use host.NewMutagenCLI(cfg, bin, exec) instead; it sets "+
				"MUTAGEN_SSH_PATH so the mutagen daemon it starts inherits "+
				"the tart-mutagen-ssh shim env",
			len(offenders), offenders,
		)
	}
}

// repoRootFromCWD walks up from the test's cwd until it finds a
// directory containing go.mod, and returns it. This keeps the test
// working whether it runs under `go test ./internal/host/…` or a
// broader `go test ./...` — no hard-coded repo path.
func repoRootFromCWD(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found walking up from %s", dir)
		}
		dir = parent
	}
}
