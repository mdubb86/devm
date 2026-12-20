package main

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingReporter records how the step on show ended.
type recordingReporter struct{ calls []string }

func (r *recordingReporter) Start(string)          {}
func (r *recordingReporter) SetTotal(int)          {}
func (r *recordingReporter) Step(d string, _ bool) { r.calls = append(r.calls, "step:"+d) }
func (r *recordingReporter) Fail()                 { r.calls = append(r.calls, "fail") }
func (r *recordingReporter) Leave()                { r.calls = append(r.calls, "leave") }
func (r *recordingReporter) Info(string)           {}
func (r *recordingReporter) Stop()                 { r.calls = append(r.calls, "stop") }
func (r *recordingReporter) Clear()                {}

// Stopping waiting leaves the step on show unmarked, on a terminal too:
// the host is still running it, so it is neither done (Stop would mark
// it ✓) nor failed.
func TestHostFollow_StopWaitingLeavesTheStepUnmarked(t *testing.T) {
	rec := &recordingReporter{}
	var out bytes.Buffer
	s := &hostStream{out: &out, reporter: rec, line: func(string) {}}
	sig := make(chan os.Signal, 2)
	f := &hostFollow[string, string]{
		stream: s,
		sig:    sig,
		call: func(ctx context.Context, onEvent func(string)) (string, error) {
			onEvent("boot")
			sig <- os.Interrupt
			sig <- os.Interrupt
			<-ctx.Done()
			return "", ctx.Err()
		},
		isResult: func(string) bool { return false },
		render:   s.step,
		cancel:   func(context.Context) error { return nil },
		ended:    func(error) bool { return false },
		stoppedWaiting: func(bool, bool) string {
			return "stopped waiting"
		},
	}
	o, err := f.follow(context.Background())
	require.NoError(t, err)
	assert.True(t, o.stoppedWaiting)
	assert.Equal(t, []string{"step:boot", "leave"}, rec.calls)
}
