package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/orchestrator"
	"github.com/mdubb86/devm/internal/termsafe"
	"github.com/mdubb86/devm/internal/wire"
)

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Cold-start (or adopt-in-place) the sandbox",
	Long: `Brings the sandbox up: cold-starts if stopped, adopts in place if
running-but-not-provisioned. This is the sole command that reads
` + "`devm.yaml`" + ` for apply, so it is also the sole command that
refuses when devm.yaml has changed since it was last approved.

The daemon runs the start; this command shows its progress. Ctrl-C
cancels the start and waits for the daemon to clean up; a second Ctrl-C
stops waiting. Returns after the VM is provisioned and ` + "`devm.target`" + ` is
up. Attach a shell with ` + "`devm shell`" + `.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return fmt.Errorf("devm start takes no arguments (got %v)", args)
		}
		cmd.SilenceUsage = true
		ident := cfg // capture package identity cfg before it's shadowed below
		if err := daemonInSync(cmd.Context(), ident); err != nil {
			return err
		}
		project, err := resolveProject(ident)
		if err != nil {
			return err
		}
		return startAndExit(cmd.Context(), ident, project)
	},
}

// runStartFn is the test seam for the start that startAndExit runs (and
// so the start reconcile's recreate path runs after its stop).
var runStartFn = runStart

// startAndExit runs project's start with Ctrl-C wired to cancel it, and
// exits with the start's code when it did not succeed.
func startAndExit(ctx context.Context, ident identity.Config, project LocalProject) error {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	code, err := runStartFn(ctx, ident, project, os.Stderr, sig)
	if err != nil {
		return err
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

// runStart starts project in the daemon and renders the start's
// progress on out until its result arrives. The first signal on sig
// cancels the start and keeps showing its cleanup; the second stops
// waiting. It returns the exit code: 0 when the start succeeded, 130
// when it was cancelled or the user stopped waiting, 1 with the error
// otherwise. Only a cancel stops the start: the connection ending for
// any other reason leaves it running in the daemon.
func runStart(ctx context.Context, ident identity.Config, project LocalProject, out io.Writer, sig <-chan os.Signal) (int, error) {
	if err := daemonHandshake(ctx, ident, project.Name); err != nil {
		return 1, err
	}
	stepTimeout, err := installStepTimeoutFromEnv()
	if err != nil {
		return 1, err
	}
	req := &hostv1.StartProjectRequest{
		Project:                   project.Name,
		MacCwd:                    project.MacCwd,
		SshAuthSock:               sshAuthSockFromEnv(),
		InstallStepTimeoutSeconds: stepTimeout,
	}

	// A Ctrl-C before the request goes out ends the command with nothing
	// started.
	select {
	case <-sig:
		return 130, nil
	default:
	}

	c := client.New(ident)
	r := newStartRenderer(out)
	defer r.reporter.Stop()
	f := &hostFollow[*hostv1.StartEvent, *hostv1.StartResult]{
		stream: r.hostStream,
		sig:    sig,
		call: func(ctx context.Context, onEvent func(*hostv1.StartEvent)) (*hostv1.StartResult, error) {
			return c.StartProject(ctx, req, onEvent)
		},
		isResult: func(ev *hostv1.StartEvent) bool { return ev.GetResult() != nil },
		render:   r.event,
		cancel:   func(ctx context.Context) error { return c.CancelStart(ctx, project.Name) },
		ended: func(err error) bool {
			var notFound *client.HostNotFound
			return errors.As(err, &notFound)
		},
		cancelling:   fmt.Sprintf("cancelling the start of %s; cleaning up (Ctrl-C again to stop waiting)", project.Name),
		cancelFailed: "cancel the start of " + project.Name,
		stoppedWaiting: func(registered, accepted bool) string {
			switch {
			case !registered:
				// The cancel was never sent: nothing is cleaning up, and
				// the start may still run.
				return fmt.Sprintf("stopped waiting before the start of %s was confirmed; `devm status` shows it, `devm stop` cancels it", project.Name)
			case !accepted:
				return fmt.Sprintf("stopped waiting; the start of %s may still be running; `devm status` shows it, `devm stop` cancels it", project.Name)
			}
			return fmt.Sprintf("stopped waiting; the host is still cleaning up %s; `devm status` shows when it is done", project.Name)
		},
	}
	o, err := f.follow(ctx)
	if err != nil {
		return 1, err
	}
	if o.stoppedWaiting {
		return 130, nil
	}
	return r.result(project.Name, o.res, o.cancelledHere)
}

// startRenderer shows a start's events: steps on the spinner, guest
// output as it arrives, and warnings. The guest's output also drives
// the provisioning spinner and is kept for a failure's dump.
type startRenderer struct {
	*hostStream
	progress *orchestrator.ProvisionProgress
}

func newStartRenderer(out io.Writer) *startRenderer {
	s := newHostStream(out)
	progress := orchestrator.NewProvisionProgress(s.reporter)
	s.line = terminalLines(out, progress.Line)
	return &startRenderer{hostStream: s, progress: progress}
}

func (r *startRenderer) event(ev *hostv1.StartEvent) {
	switch e := ev.Event.(type) {
	case *hostv1.StartEvent_Step:
		r.step(e.Step.GetLabel())
	case *hostv1.StartEvent_Line:
		r.line(e.Line.GetText())
	case *hostv1.StartEvent_Warning:
		r.warning(e.Warning.GetText())
	case *hostv1.StartEvent_Result:
		// runStart takes the result from StartProject's return.
	}
}

// result turns the start's result into runStart's exit code and error.
// cancelledHere is whether this command asked for the cancel, and so
// has already said why the start stops.
func (r *startRenderer) result(project string, res *hostv1.StartResult, cancelledHere bool) (int, error) {
	switch res.GetState() {
	case hostv1.StartState_START_STATE_SUCCEEDED:
		return 0, nil
	case hostv1.StartState_START_STATE_CANCELLED:
		r.reporter.Fail()
		if !cancelledHere {
			fmt.Fprintf(r.out, "the start of %s was cancelled\n", project)
		}
		return 130, nil
	case hostv1.StartState_START_STATE_FAILED:
		r.reporter.Fail()
		fmt.Fprint(r.out, r.progress.FailureOutput())
		msg := res.GetError()
		if res.Stage != nil {
			msg = res.GetStage() + ": " + msg
		}
		return 1, errors.New(msg)
	}
	return 1, fmt.Errorf("the start of %s ended in state %s", project, res.GetState())
}

// terminalLines returns a line handler for the guest's provisioning
// output that shows each line on w and passes it to onLine, with control
// and escape characters shown, not acted on. A line a program redraws
// with carriage returns shows as the lines it drew; the empty pieces
// around those returns are not lines of output.
func terminalLines(w io.Writer, onLine func(line string)) func(line string) {
	show := func(line string) {
		fmt.Fprintln(w, line)
		onLine(line)
	}
	return func(line string) {
		if !strings.Contains(line, "\r") {
			show(termsafe.Stream(line))
			return
		}
		for _, piece := range strings.Split(termsafe.Stream(line), "\n") {
			if piece != "" {
				show(piece)
			}
		}
	}
}

// installStepTimeoutFromEnv returns wire.InstallStepTimeoutEnv's
// value for the start request: nil when unset. A value that is not a
// whole number cannot be sent and is refused here; the host refuses one
// that is not positive.
func installStepTimeoutFromEnv() (*int32, error) {
	v := os.Getenv(wire.InstallStepTimeoutEnv)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return nil, wire.InvalidInstallStepTimeout(v)
	}
	seconds := int32(n)
	return &seconds, nil
}

// sshAuthSockFromEnv is the CLI's SSH_AUTH_SOCK, nil when unset: the
// daemon cannot reach the user's login session's agent socket itself.
func sshAuthSockFromEnv() *string {
	v := os.Getenv("SSH_AUTH_SOCK")
	if v == "" {
		return nil
	}
	return &v
}

func init() {
	rootCmd.AddCommand(startCmd)
}
