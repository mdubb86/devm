package hostapi

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestGeneratedCodeIsCurrent regenerates hostv1 into a temp dir and requires
// the committed files to match it exactly. GOPROXY=off makes any attempt to
// reach the network fail the run instead of silently downloading.
func TestGeneratedCodeIsCurrent(t *testing.T) {
	env := append(os.Environ(), "GOPROXY=off")

	locate := exec.Command("go", "-C", "../../tools/buf", "tool", "-n", "buf")
	locate.Env = env
	bufPath, err := locate.Output()
	if err != nil {
		t.Fatalf("locate buf: %v\n%s", err, exitStderr(err))
	}

	out := t.TempDir()
	gen := exec.Command(strings.TrimSpace(string(bufPath)), "generate", "--output", out)
	gen.Env = env
	if combined, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("buf generate: %v\n%s", err, combined)
	}

	generated := listFiles(t, filepath.Join(out, "hostv1"))
	if len(generated) == 0 {
		t.Fatal("buf generate produced no files")
	}
	committed := listFiles(t, "hostv1")
	if strings.Join(generated, ",") != strings.Join(committed, ",") {
		t.Fatalf("hostv1 files differ: generated %v, committed %v; run `just proto`", generated, committed)
	}
	for _, name := range generated {
		want := readFile(t, filepath.Join(out, "hostv1", name))
		got := readFile(t, filepath.Join("hostv1", name))
		if !bytes.Equal(got, want) {
			t.Errorf("hostv1/%s is stale; run `just proto`", name)
		}
	}
}

func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func exitStderr(err error) []byte {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.Stderr
	}
	return nil
}
