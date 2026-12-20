package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/mdubb86/devm/internal/status"
	"github.com/mdubb86/devm/internal/termsafe"
)

// hostStream shows a host call's events: steps on the spinner, the
// host's output lines as they arrive, and warnings.
type hostStream struct {
	out      io.Writer
	reporter status.Reporter
	// line shows one output line.
	line func(line string)
	// lastStep is the label of the step on show; empty before the first.
	lastStep string
}

func newHostStream(out io.Writer) *hostStream {
	return &hostStream{
		out:      out,
		reporter: status.New(out),
		line:     terminalLines(out, func(string) {}),
	}
}

func (s *hostStream) step(label string) {
	s.lastStep = label
	s.reporter.Step(label, false)
}

func (s *hostStream) warning(text string) {
	fmt.Fprintf(s.out, "warning: %s\n", termsafe.String(text))
}

// endSteps closes the step on show: done when it is one of stepsDone,
// failed otherwise.
func (s *hostStream) endSteps(stepsDone []string) {
	if s.lastStep != "" && !slices.Contains(stepsDone, s.lastStep) {
		s.reporter.Fail()
		return
	}
	s.reporter.Stop()
}

// hostFollow follows one streamed host call to its result, with Ctrl-C
// wired: the first signal on sig asks the host to stop the call and
// keeps showing its progress; the second stops waiting. Only the cancel
// stops the call: the connection ending for any other reason leaves it
// running on the host.
type hostFollow[E, R any] struct {
	stream *hostStream
	sig    <-chan os.Signal
	// call makes the host call, handing each event to onEvent, and
	// returns its result.
	call func(ctx context.Context, onEvent func(E)) (R, error)
	// isResult is whether an event is the result, the call's last.
	isResult func(E) bool
	render   func(E)
	// cancel asks the host to stop the call; ended is whether its error
	// says the call has already ended.
	cancel func(ctx context.Context) error
	ended  func(err error) bool
	// cancelling is said on the first Ctrl-C; cancelFailed heads a
	// cancel that failed.
	cancelling, cancelFailed string
	// stoppedWaiting is said on the second Ctrl-C. registered is whether
	// the host had registered the call; accepted whether it took the
	// cancel.
	stoppedWaiting func(registered, accepted bool) string
}

// afterCancelAnswer runs once a followed host call's cancel has been
// answered; a test seam, so a test can act after it.
var afterCancelAnswer = func() {}

// cancelTimeout bounds the cancel request; the daemon answers it at once.
const cancelTimeout = 5 * time.Second

// followOutcome is how a followed call ended.
type followOutcome[R any] struct {
	res R
	// cancelledHere is whether this command asked for the cancel, and
	// so has already said why the call stops.
	cancelledHere bool
	// stoppedWaiting is whether the user stopped waiting; res is then
	// unset.
	stoppedWaiting bool
}

func (h *hostFollow[E, R]) follow(ctx context.Context) (followOutcome[R], error) {
	out := h.stream.out
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	// onEvent hands each event to the loop below and waits for it to be
	// taken, so every event is rendered before the call returns.
	events := make(chan E)
	type outcome struct {
		res R
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := h.call(streamCtx, func(ev E) {
			select {
			case events <- ev:
			case <-streamCtx.Done():
			}
		})
		done <- outcome{res, err}
	}()

	// The cancel runs off the loop, so a daemon slow to answer it never
	// holds up a second Ctrl-C.
	cancelled := make(chan error, 1)
	cancelInFlight := false
	sendCancel := func() {
		cancelInFlight = true
		go func() {
			cancelCtx, stop := context.WithTimeout(ctx, cancelTimeout)
			defer stop()
			cancelled <- h.cancel(cancelCtx)
		}()
	}
	// cancelAccepted is whether the daemon has taken the cancel. Until
	// it answers, or when it refuses, the call may run on.
	cancelAccepted := false
	// reportCancel shows a cancel that failed. The call no longer
	// running means it has ended: its result is on the way and says how.
	reportCancel := func(err error) {
		cancelInFlight = false
		cancelAccepted = err == nil || h.ended(err)
		if !cancelAccepted {
			fmt.Fprintf(out, "%s: %s\n", h.cancelFailed, termsafe.String(err.Error()))
		}
		afterCancelAnswer()
	}

	// registered is whether the daemon has registered the call, which it
	// has once the first event arrives; a cancel sent before then finds
	// no call, so a Ctrl-C before it is held until then.
	registered, cancelling := false, false
	// The host may still be running the step on show: it is left
	// unmarked, neither done nor failed.
	stopWaiting := func() (followOutcome[R], error) {
		h.stream.reporter.Leave()
		fmt.Fprintln(out, h.stoppedWaiting(registered, cancelAccepted))
		return followOutcome[R]{stoppedWaiting: true}, nil
	}
	for {
		select {
		case ev := <-events:
			if !registered {
				registered = true
				if cancelling && !h.isResult(ev) {
					sendCancel()
				}
			}
			h.render(ev)
		case o := <-done:
			// A cancel's answer comes before the call's end, so it is
			// shown before the outcome, never dropped.
			if cancelInFlight {
				select {
				case err := <-cancelled:
					reportCancel(err)
				case <-h.sig:
					return stopWaiting()
				}
			}
			if o.err != nil {
				// A step is on show only once the call is registered.
				if registered {
					h.stream.reporter.Fail()
				}
				return followOutcome[R]{}, o.err
			}
			return followOutcome[R]{res: o.res, cancelledHere: cancelling}, nil
		case err := <-cancelled:
			reportCancel(err)
		case <-h.sig:
			if cancelling {
				return stopWaiting()
			}
			cancelling = true
			fmt.Fprintln(out, h.cancelling)
			if registered {
				sendCancel()
			}
		}
	}
}
