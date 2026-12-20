// Package gittest runs git for tests with the developer's global and
// system git config shut out, so no test depends on the machine it runs
// on: commit signing, an init template that installs hooks, or a url
// rewrite would otherwise change what git does. Every test that starts
// git goes through it (TestEveryTestGitGoesThroughGittest).
package gittest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// pins shut out the global and system config, and give commits an
// author, which the global config would otherwise supply.
var pins = []string{
	"GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_CONFIG_NOSYSTEM=1",
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
}

// Command is git with args in dir, under the pins.
func Command(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), pins...)
	return cmd
}

// Run runs git with args in dir and returns its trimmed combined
// output, failing t if git fails.
func Run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := Command(dir, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Isolate sets the pins in the test's own environment, for a test whose
// code under test starts git itself. It uses t.Setenv, so the test
// cannot run in parallel.
func Isolate(t testing.TB) {
	t.Helper()
	for _, kv := range pins {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
}
