package main

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// updateGoldens rewrites the golden files from what the tests print:
// go test ./cmd/devm -run 'CLI_' -update. Review the diff before
// committing it; a golden pins output the user sees.
var updateGoldens = flag.Bool("update", false, "rewrite the golden files under testdata/ from the output the tests produce")

// testdataDir is the package's testdata directory, found before any
// test changes directory.
var testdataDir = func() string {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return filepath.Join(wd, "testdata")
}()

// assertGolden compares got with the golden file testdata/<path...>,
// or with -update writes got there.
func assertGolden(t *testing.T, got string, path ...string) {
	t.Helper()
	file := filepath.Join(append([]string{testdataDir}, path...)...)
	if *updateGoldens {
		require.NoError(t, os.WriteFile(file, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}
