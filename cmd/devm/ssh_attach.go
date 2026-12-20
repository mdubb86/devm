package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/mdubb86/devm/internal/guestpath"
	"github.com/mdubb86/devm/internal/shellquote"
)

// stdinKind is what the CLI's stdin is, which picks ssh's stdin flag.
type stdinKind int

const (
	stdinTerminal stdinKind = iota
	stdinNull
	stdinPipe
)

// classifyStdin reports what f is: a terminal, the null device, or
// anything else (a pipe, a redirected file, a socket).
func classifyStdin(f *os.File) (stdinKind, error) {
	if term.IsTerminal(int(f.Fd())) {
		return stdinTerminal, nil
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat stdin: %w", err)
	}
	nullFi, err := os.Stat(os.DevNull)
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", os.DevNull, err)
	}
	if os.SameFile(fi, nullFi) {
		return stdinNull, nil
	}
	return stdinPipe, nil
}

// forwardEnv are the host's terminal variables ssh sends to the guest,
// which its sshd accepts (AcceptEnv in image/provision-base.sh), so a
// TUI there sees the real terminal: TERM and COLORTERM drive colour and
// keybindings, LANG and LC_* the locale (the base image generates
// en_US.UTF-8).
var forwardEnv = []string{"TERM", "COLORTERM", "LANG", "LC_ALL", "LC_CTYPE"}

// sshArgv is the ssh command line that runs remote in the guest alias
// names, through devm's own ssh_config alone (-F, so neither the user's
// ~/.ssh/config nor /etc/ssh/ssh_config applies). LogLevel=ERROR drops
// ssh's "Connection … closed" and keeps its real errors. A terminal
// stdin gets a PTY (-t); /dev/null is not read at all (-n); anything
// else is passed to the command as a pipe.
func sshArgv(sshConfig, alias string, stdin stdinKind, sendEnv []string, remote string) []string {
	argv := []string{"ssh", "-F", sshConfig, "-o", "LogLevel=ERROR"}
	for _, name := range sendEnv {
		argv = append(argv, "-o", "SendEnv="+name)
	}
	switch stdin {
	case stdinTerminal:
		argv = append(argv, "-t")
	case stdinNull:
		argv = append(argv, "-n")
	}
	return append(argv, alias, remote)
}

// sshEnv is environ for ssh, and the forwardEnv names it sends, in
// forwardEnv order: the ones set and non-empty. A forwarded name set
// but empty is removed, because an empty LC_ALL in the guest overrides
// its locale with nothing.
func sshEnv(environ []string) (env []string, sendEnv []string) {
	set := map[string]bool{}
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if slices.Contains(forwardEnv, name) {
			if value == "" {
				continue
			}
			set[name] = true
		}
		env = append(env, kv)
	}
	for _, name := range forwardEnv {
		if set[name] {
			sendEnv = append(sendEnv, name)
		}
	}
	return env, sendEnv
}

// remoteCommand is the single argument ssh hands the guest's shell: the
// guest wrapper, which sources the project env and cds to the
// workspace, running cmd with args, each quoted so the guest's shell
// passes it through unexpanded. A terminfo blob (captureHostTerminfo)
// rides in front as DEVM_TERMINFO_BLOB, which the wrapper installs; its
// base64 alphabet needs no quoting.
func remoteCommand(terminfoB64 string, cmd string, args []string) string {
	var b strings.Builder
	if terminfoB64 != "" {
		b.WriteString("DEVM_TERMINFO_BLOB=" + terminfoB64 + " ")
	}
	b.WriteString(guestpath.Wrapper)
	for _, a := range append([]string{cmd}, args...) {
		b.WriteString(" " + shellquote.Quote(a))
	}
	return b.String()
}

// captureHostTerminfo is `infocmp -x "$TERM"` on the Mac, base64
// encoded, for the guest wrapper to install when the guest's terminfo
// db lacks the entry; "" when there is nothing to send (no $TERM, no
// infocmp, an unknown entry, empty output, or slower than a second,
// which a local infocmp never is). The guest then uses whatever entries
// it ships.
func captureHostTerminfo() string {
	term := os.Getenv("TERM")
	if term == "" {
		return ""
	}
	if _, err := exec.LookPath("infocmp"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "infocmp", "-x", term).Output()
	if err != nil {
		return ""
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(out)
}

// execSSH replaces the CLI process with ssh (argv0 is its path); a test
// replaces it.
var execSSH = func(argv0 string, argv, env []string) error { return syscall.Exec(argv0, argv, env) }
