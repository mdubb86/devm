package shellquote

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A value carrying a command substitution and an embedded quote must
// come back from the shell byte for byte, with nothing executed.
func TestQuote_ShellReadsValueBackLiterally(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "should_not_exist")
	value := "it's $(touch " + marker + ") `id` \"x\""

	out, err := exec.Command("sh", "-c", "printf '%s' "+Quote(value)).Output()
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	if string(out) != value {
		t.Fatalf("shell read back %q, want %q", out, value)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command substitution executed: marker exists")
	}
}
