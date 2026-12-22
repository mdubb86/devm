package skills

import (
	"os"
	"strings"
	"testing"
)

// TestSkillsDocs_NoPopNativeMention fails if any shipped doc mentions
// `--native` within ~120 chars of `pop`. There is no `pop --native`:
// `devm pop` is default-only (filestash URL). A doc that still says
// otherwise sends agents to a flag that does not exist.
func TestSkillsDocs_NoPopNativeMention(t *testing.T) {
	files := []string{
		"devm.md",
		"lifecycle.md",
		"schema.md",
		"../../recipes/ai/claude-assets/devm-guest.md",
	}
	const window = 120
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		s := string(b)
		for i := 0; i < len(s); {
			j := strings.Index(s[i:], "--native")
			if j < 0 {
				break
			}
			abs := i + j
			lo := abs - window
			if lo < 0 {
				lo = 0
			}
			hi := abs + window
			if hi > len(s) {
				hi = len(s)
			}
			if strings.Contains(s[lo:hi], "pop") {
				t.Errorf("%s:%d: stray `--native` near `pop` — pop has no --native flag",
					f, abs)
			}
			i = abs + len("--native")
		}
	}
}
