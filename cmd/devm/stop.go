package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/termsafe"
)

// stopSkipSnapshot bypasses the on_stop lifecycle snapshot block for
// one run. The escape hatch when a captures-failing stop must still
// proceed (e.g. backup hook is temporarily broken but the operator
// needs the VM down now).
var stopSkipSnapshot bool

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the VM (preserves disk)",
	Long: `Stops the project VM via the devm daemon supervisor. The VM
filesystem and installed tools persist; only the running state is
discarded. Re-launch with devm start. A start that is running is
cancelled first.

Ctrl-C stops the stop after the step it is on; run devm stop again to
finish it. A second Ctrl-C stops waiting.

Works when devm.yaml no longer loads, as long as its project.name is
readable. The on_stop snapshots taken are those of the config last
applied to the sandbox, not the working copy.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		ident := cfg // capture package identity cfg before it's shadowed below
		resolved, err := handshakeProject(cmd.Context(), ident)
		if err != nil {
			return err
		}
		return stopAndExit(cmd.Context(), ident, stopCommand{name: "stop"}, &hostv1.StopProjectRequest{
			Project:      resolved.Name,
			SkipSnapshot: stopSkipSnapshot,
		}, nil)
	},
}

// stopCommand is the devm command a stop or teardown runs for.
type stopCommand struct {
	// name is the command that, run again, finishes a stop it left
	// unfinished.
	name string
	// failurePrefix heads the error of a stop that failed or was
	// interrupted; a refusal is shown as the host gave it.
	failurePrefix string
}

// again says how to finish a stop that did not finish: every step is
// safe to run again.
func (c stopCommand) again() string {
	return fmt.Sprintf("run `devm %s` again to finish", c.name)
}

// stopAndExit runs req, a stop or teardown, in the daemon for cmd. A
// refusal the daemon's preview gives ends it before anything is asked or
// done; otherwise confirm, when not nil, asks the user first. Ctrl-C is
// wired to interrupt it, and it exits with the stop's code when it did
// not succeed.
func stopAndExit(ctx context.Context, ident identity.Config, cmd stopCommand, req *hostv1.StopProjectRequest, confirm func() (bool, error)) error {
	preview, err := client.New(ident).StopPreview(ctx, &hostv1.StopPreviewRequest{
		Project:      req.GetProject(),
		Destroy:      req.GetDestroy(),
		SkipSnapshot: req.GetSkipSnapshot(),
	})
	if err != nil {
		return err
	}
	if preview.Refusal != nil {
		return errors.New(preview.GetRefusal())
	}
	if confirm != nil {
		ok, err := confirm()
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(os.Stderr, "aborted")
			os.Exit(1)
		}
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	code, err := runStopFn(ctx, ident, cmd, req, os.Stderr, sig)
	if err != nil {
		return err
	}
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

// runStopFn is the test seam for the stop that stopAndExit runs.
var runStopFn = runStop

// runStop runs req, a stop or teardown, in the daemon for cmd and
// renders its progress on out until its result arrives. The first
// signal on sig asks the host to stop after the step it is on; the
// second stops waiting. It returns the exit code: 0 when the stop
// succeeded, 130 when it was interrupted or the user stopped waiting, 1
// with the error (a refusal's text as the host gave it) otherwise.
func runStop(ctx context.Context, ident identity.Config, cmd stopCommand, req *hostv1.StopProjectRequest, out io.Writer, sig <-chan os.Signal) (int, error) {
	project, verb := req.GetProject(), stopVerb(req)

	// A Ctrl-C before the request goes out ends the command with nothing
	// done.
	select {
	case <-sig:
		return 130, nil
	default:
	}

	c := client.New(ident)
	s := newHostStream(out)
	defer s.reporter.Stop()
	f := &hostFollow[*hostv1.StopEvent, *hostv1.StopResult]{
		stream: s,
		sig:    sig,
		call: func(ctx context.Context, onEvent func(*hostv1.StopEvent)) (*hostv1.StopResult, error) {
			return c.StopProject(ctx, req, onEvent)
		},
		isResult: func(ev *hostv1.StopEvent) bool { return ev.GetResult() != nil },
		render:   func(ev *hostv1.StopEvent) { renderStopEvent(s, ev) },
		cancel:   func(ctx context.Context) error { return c.CancelStop(ctx, project) },
		ended: func(err error) bool {
			var notFound *client.HostNotFound
			return errors.As(err, &notFound)
		},
		cancelling:   fmt.Sprintf("stopping the %s of %s after the step it is on (Ctrl-C again to stop waiting)", verb, project),
		cancelFailed: fmt.Sprintf("cancel the %s of %s", verb, project),
		// Whatever the cancel's fate, the host carries on to the end or
		// to the next step.
		stoppedWaiting: func(bool, bool) string {
			return fmt.Sprintf("stopped waiting; the host is still finishing %s of %s; `devm status` shows its state", verb, project)
		},
	}
	o, err := f.follow(ctx)
	if err != nil {
		return 1, fmt.Errorf("%s%w", cmd.failurePrefix, err)
	}
	if o.stoppedWaiting {
		return 130, nil
	}
	return stopResult(s, cmd, verb, project, o.res)
}

// stopVerb is the command that runs req: teardown when it destroys the
// VM.
func stopVerb(req *hostv1.StopProjectRequest) string {
	if req.GetDestroy() {
		return "teardown"
	}
	return "stop"
}

func renderStopEvent(s *hostStream, ev *hostv1.StopEvent) {
	switch e := ev.Event.(type) {
	case *hostv1.StopEvent_Step:
		s.step(e.Step.GetLabel())
	case *hostv1.StopEvent_Line:
		s.line(e.Line.GetText())
	case *hostv1.StopEvent_Warning:
		s.warning(e.Warning.GetText())
	case *hostv1.StopEvent_Result:
		// runStop takes the result from StopProject's return.
	}
}

// stopResult turns a stop's result into runStop's exit code and error.
func stopResult(s *hostStream, cmd stopCommand, verb, project string, res *hostv1.StopResult) (int, error) {
	s.endSteps(res.GetStepsDone())
	switch res.GetState() {
	case hostv1.StopState_STOP_STATE_SUCCEEDED:
		return 0, nil
	case hostv1.StopState_STOP_STATE_REFUSED:
		return 1, errors.New(res.GetError())
	case hostv1.StopState_STOP_STATE_FAILED:
		return 1, fmt.Errorf("%s%s\n%s", cmd.failurePrefix, res.GetError(), cmd.again())
	case hostv1.StopState_STOP_STATE_INTERRUPTED:
		if done := res.GetStepsDone(); len(done) > 0 {
			fmt.Fprintf(s.out, "the %s of %s stopped after: %s\n", verb, project, strings.Join(done, ", "))
		} else {
			fmt.Fprintf(s.out, "the %s of %s stopped before its first step\n", verb, project)
		}
		if res.Error != nil {
			fmt.Fprintln(s.out, termsafe.String(cmd.failurePrefix+res.GetError()))
		}
		fmt.Fprintln(s.out, cmd.again())
		return 130, nil
	}
	return 1, fmt.Errorf("%sthe %s of %s ended in state %s", cmd.failurePrefix, verb, project, res.GetState())
}

func init() {
	stopCmd.Flags().BoolVar(&stopSkipSnapshot, "skip-snapshot", false, "skip lifecycle snapshots for this run")
	rootCmd.AddCommand(stopCmd)
}
