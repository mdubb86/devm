package main

import (
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBuildBashArgs_InsertsDoubleDashBeforeFnArgs(t *testing.T) {
	// Without `--`, bash's own option parser eats a leading `-arg` and
	// either errors or prints its own help instead of running the user's
	// function.
	args := buildBashArgs([]string{"--debug", "val"})
	assert.Equal(t, []string{"-s", "--", "--debug", "val"}, args)
}

func TestBuildBashArgs_NoFnArgs_StillTerminatesOptions(t *testing.T) {
	args := buildBashArgs(nil)
	assert.Equal(t, []string{"-s", "--"}, args)
}

func TestExitCodeFromExitError_SignalDeath_Is128PlusSignal(t *testing.T) {
	// `exit 130` would make ProcessState.ExitCode() return 130 directly;
	// we need a REAL signal death to exercise the WaitStatus path.
	cmd := exec.Command("bash", "-c", "kill -INT $$; sleep 5")
	err := cmd.Run()
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected *exec.ExitError, got %T: %v", err, err)
	}
	// Sanity: this IS the signal-death path (ExitCode is -1).
	assert.Equal(t, -1, ee.ExitCode(),
		"precondition: signal death returns ExitCode()=-1 (the 255-flattening bug)")
	assert.Equal(t, 128+int(syscall.SIGINT), exitCodeFromExitError(ee),
		"signal death must map to 128+N (130 for SIGINT), not -1/255")
}

func TestExitCodeFromExitError_NormalExit_PassesThrough(t *testing.T) {
	cmd := exec.Command("bash", "-c", "exit 7")
	err := cmd.Run()
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected *exec.ExitError, got %T: %v", err, err)
	}
	assert.Equal(t, 7, exitCodeFromExitError(ee))
}
