package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"

	"github.com/mdubb86/devm/internal/identity"
)

// guestSSH is ssh to an attached project, running a guest script.
type guestSSH func(script string) *exec.Cmd

// dialGuest attaches to project through the daemon and returns ssh to
// it. A refusal is the host's text alone.
func dialGuest(ctx context.Context, ident identity.Config, project string) (guestSSH, error) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("find ssh: %w", err)
	}
	target, err := attachProject(ident, project)
	if err != nil {
		return nil, err
	}
	return func(script string) *exec.Cmd {
		argv := sshArgv(target.SSHConfigPath, target.HostAlias, stdinPipe, nil, script)
		return exec.CommandContext(ctx, sshPath, argv[1:]...)
	}, nil
}

// run runs script with stdin and stdout, keeping its stderr for the
// error.
func (ssh guestSSH) run(script string, stdin io.Reader, stdout io.Writer) error {
	cmd := ssh(script)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return sshFailure(err, stderr.String())
	}
	return nil
}

// send runs script with write feeding its stdin.
func (ssh guestSSH) send(script string, write func(io.Writer) error) error {
	cmd := ssh(script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("run ssh: %w", err)
	}
	writeErr := write(stdin)
	if err := stdin.Close(); writeErr == nil {
		writeErr = err
	}
	waitErr := cmd.Wait()
	// A guest that stops reading (its script failed) breaks the pipe;
	// its stderr says why. Any other write failure is the Mac side's.
	if writeErr != nil && !errors.Is(writeErr, syscall.EPIPE) {
		return writeErr
	}
	if waitErr != nil {
		return sshFailure(waitErr, stderr.String())
	}
	return writeErr
}

// sshFailure is the error for an ssh that failed: what it (or the
// guest script) wrote to stderr, else how it exited.
func sshFailure(err error, stderr string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return errors.New(msg)
	}
	return fmt.Errorf("ssh: %w", err)
}
