package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// fakeStartDaemon serves POST /project/start and /project/start/cancel
// on the prod identity's socket under a fresh HOME. serve writes the
// start's events; it runs once per start request.
type fakeStartDaemon struct {
	mu      sync.Mutex
	req     *hostv1.StartProjectRequest
	cancels int
	// cancelled is closed by the first cancel request.
	cancelled chan struct{}
	// streaming is closed once serve has flushed its first event.
	streaming chan struct{}
	// starts counts start requests.
	starts int
	// onCancel, when set, answers a cancel request after it is counted;
	// otherwise the cancel succeeds.
	onCancel func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeStartDaemon) cancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancels
}

// startStream writes events as NDJSON lines, flushing each.
type startStream struct {
	w  http.ResponseWriter
	rc *http.ResponseController
	t  *testing.T
}

func (s startStream) send(ev *hostv1.StartEvent) {
	line, err := protojson.Marshal(ev)
	require.NoError(s.t, err)
	_, err = s.w.Write(append(line, '\n'))
	require.NoError(s.t, err)
	require.NoError(s.t, s.rc.Flush())
}

func stepEvent(label string) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: label}}}
}

func lineEvent(text string) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Line{Line: &hostv1.OutputLine{Text: text}}}
}

func warningEvent(text string) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Warning{Warning: &hostv1.Warning{Text: text}}}
}

func resultEvent(res *hostv1.StartResult) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: res}}
}

// startFakeStartDaemon listens on identity.Prod's socket. status, when
// not 200, is the start's whole answer; otherwise serve writes its
// events.
func startFakeStartDaemon(t *testing.T, status int, serve func(f *fakeStartDaemon, s startStream, r *http.Request)) *fakeStartDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-start-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)

	f := &fakeStartDaemon{cancelled: make(chan struct{}), streaming: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/project/start", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		req := &hostv1.StartProjectRequest{}
		require.NoError(t, protojson.Unmarshal(body, req))
		f.mu.Lock()
		f.req = req
		f.starts++
		f.mu.Unlock()
		if status == http.StatusConflict {
			// The daemon's 409 body is the host's refusal, verbatim.
			w.WriteHeader(status)
			_, _ = w.Write([]byte((&host.StartRunningError{Project: "p"}).Error()))
			return
		}
		if status != http.StatusOK {
			http.Error(w, "refused", status)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		serve(f, startStream{w: w, rc: http.NewResponseController(w), t: t}, r)
	})
	mux.HandleFunc("/project/start/cancel", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "p", r.URL.Query().Get("project"))
		f.mu.Lock()
		f.cancels++
		if f.cancels == 1 {
			close(f.cancelled)
		}
		onCancel := f.onCancel
		f.mu.Unlock()
		if onCancel != nil {
			onCancel(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ln, err := net.Listen("unix", identity.Prod.SocketPath())
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

var startProject = LocalProject{Name: "p", MacCwd: "/Users/x/p"}

// runStartAsync runs runStart in the background, returning its outcome
// on the channel.
type startOutcome struct {
	code int
	err  error
}

func runStartAsync(out io.Writer, sig <-chan os.Signal) <-chan startOutcome {
	done := make(chan startOutcome, 1)
	go func() {
		code, err := runStart(context.Background(), identity.Prod, startProject, out, sig)
		done <- startOutcome{code, err}
	}()
	return done
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitOutcome(t *testing.T, done <-chan startOutcome) startOutcome {
	t.Helper()
	select {
	case o := <-done:
		return o
	case <-time.After(5 * time.Second):
		t.Fatal("runStart did not return")
	}
	return startOutcome{}
}

// syncBuffer is a bytes.Buffer safe to read while runStart writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// shownWriter is a syncBuffer that closes shown once want has been
// written, so a test knows the CLI got that far.
type shownWriter struct {
	syncBuffer
	want  string
	once  sync.Once
	shown chan struct{}
}

func newShownWriter(want string) *shownWriter {
	return &shownWriter{want: want, shown: make(chan struct{})}
}

// newFirstCtrlCWriter shows when the first Ctrl-C has been handled.
func newFirstCtrlCWriter() *shownWriter {
	return newShownWriter("cancelling the start of p;")
}

func (w *shownWriter) Write(p []byte) (int, error) {
	n, err := w.syncBuffer.Write(p)
	if strings.Contains(w.String(), w.want) {
		w.once.Do(func() { close(w.shown) })
	}
	return n, err
}

func TestStartRendersAndSucceeds(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("starting up"))
		s.send(stepEvent("provisioning"))
		s.send(lineEvent("::devm:stage:packages::"))
		s.send(lineEvent("installing jq"))
		s.send(warningEvent("route app.p.test: in use"))
		s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
	})
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("DEVM_INSTALL_STEP_TIMEOUT_S", "7")

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, code)

	f.mu.Lock()
	want := &hostv1.StartProjectRequest{
		Project:                   "p",
		MacCwd:                    "/Users/x/p",
		SshAuthSock:               proto.String("/tmp/agent.sock"),
		InstallStepTimeoutSeconds: proto.Int32(7),
	}
	assert.True(t, proto.Equal(want, f.req), "request: %v", f.req)
	f.mu.Unlock()

	assert.Equal(t, strings.Join([]string{
		"[devm] starting up",
		"[devm] provisioning",
		"::devm:stage:packages::",
		"[devm] apt install packages",
		"installing jq",
		"warning: route app.p.test: in use",
	}, "\n")+"\n", out.String())
}

// Unset, SSH_AUTH_SOCK and DEVM_INSTALL_STEP_TIMEOUT_S are left out of
// the request: the host applies its default.
func TestStartLeavesUnsetEnvOut(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
	})
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("DEVM_INSTALL_STEP_TIMEOUT_S", "")

	code, err := runStart(context.Background(), identity.Prod, startProject, io.Discard, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Nil(t, f.req.SshAuthSock)
	assert.Nil(t, f.req.InstallStepTimeoutSeconds)
}

// A step timeout that is not a whole number cannot be sent: the CLI
// refuses it before any start. A whole number the host refuses (≤0)
// is the host's to refuse.
func TestStartRefusesANonNumericStepTimeout(t *testing.T) {
	for _, bad := range []string{"ten", "1.5", " 30", "99999999999"} {
		t.Run(bad, func(t *testing.T) {
			f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
				s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
			})
			t.Setenv("DEVM_INSTALL_STEP_TIMEOUT_S", bad)

			code, err := runStart(context.Background(), identity.Prod, startProject, io.Discard, nil)
			require.Error(t, err)
			assert.Equal(t, 1, code)
			assert.Equal(t, `DEVM_INSTALL_STEP_TIMEOUT_S="`+bad+`": must be a positive whole number of seconds`, err.Error())
			f.mu.Lock()
			defer f.mu.Unlock()
			assert.Equal(t, 0, f.starts, "no start is sent")
		})
	}
}

func TestStartFailurePrintsStageAndExits1(t *testing.T) {
	startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("provisioning"))
		s.send(lineEvent("::devm:stage:install::"))
		s.send(lineEvent("E: boom"))
		s.send(resultEvent(&hostv1.StartResult{
			State: hostv1.StartState_START_STATE_FAILED,
			Stage: proto.String("provisioning"),
			Error: proto.String(`provision: provision stage "install": provisioning script exited 1`),
		}))
	})

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.Error(t, err)
	assert.Equal(t, 1, code)
	assert.Equal(t, `provisioning: provision: provision stage "install": provisioning script exited 1`, err.Error())
	// The line shows as it arrives, then again in the failure dump.
	assert.Equal(t, 2, strings.Count(out.String(), "E: boom\n"), out.String())
	assert.True(t, strings.HasSuffix(out.String(), "[devm] FAILED\nE: boom\n"), out.String())
}

func TestFirstCtrlCCancelsAndWaits(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-f.cancelled
		s.send(stepEvent("rolling back"))
		s.send(resultEvent(&hostv1.StartResult{
			State: hostv1.StartState_START_STATE_CANCELLED,
			Stage: proto.String("provisioning"),
			Error: proto.String("context canceled"),
		}))
	})

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.Equal(t, 1, f.cancelCount())
	assert.Contains(t, out.String(), "cancelling the start of p; cleaning up (Ctrl-C again to stop waiting)\n")
	assert.Contains(t, out.String(), "[devm] rolling back\n", "the CLI keeps reading after the cancel")
	assert.True(t, strings.HasSuffix(out.String(), "[devm] rolling back\n[devm] FAILED\n"),
		"a cancelled start's last step is not shown as done:\n%s", out.String())
	assert.NotContains(t, out.String(), "was cancelled", "the Ctrl-C here already said why")
}

// A start cancelled from elsewhere — `devm stop` in another terminal —
// says so, rather than exiting 130 with no word.
func TestStartCancelledElsewhereSaysSo(t *testing.T) {
	startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("provisioning"))
		s.send(resultEvent(&hostv1.StartResult{
			State: hostv1.StartState_START_STATE_CANCELLED,
			Stage: proto.String("provisioning"),
			Error: proto.String("context canceled"),
		}))
	})

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.NoError(t, err)
	assert.Equal(t, 130, code)
	assert.Equal(t, "[devm] provisioning\n[devm] FAILED\nthe start of p was cancelled\n", out.String())
}

// Events that end without a result leave the step unfinished, and the
// error says the start may still be running.
func TestStartEventsEndingWithoutAResult(t *testing.T) {
	startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("provisioning"))
	})

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.Error(t, err)
	assert.Equal(t, 1, code)
	assert.Equal(t, "project/start: the events ended without a result; "+
		"the start may still be running — `devm status` shows it, `devm stop` cancels it", err.Error())
	assert.Equal(t, "[devm] provisioning\n[devm] FAILED\n", out.String())
}

// A cancel the daemon refused cancelled nothing: a second Ctrl-C does
// not claim the host is cleaning up.
func TestSecondCtrlCAfterAFailedCancel(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, r *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-r.Context().Done()
	})
	f.onCancel = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}

	out := newShownWriter("cancel the start of p: ")
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt
	waitClosed(t, out.shown, "the cancel's failure")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.NotContains(t, out.String(), "FAILED", "the host still runs the step")
	assert.True(t, strings.HasSuffix(out.String(),
		"stopped waiting; the start of p may still be running; `devm status` shows it, `devm stop` cancels it\n"), out.String())
	assert.NotContains(t, out.String(), "cleaning up p")
}

func TestSecondCtrlCStopsWaiting(t *testing.T) {
	answered := cancelAnswerTaken(t)
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, r *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-r.Context().Done()
	})

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt
	waitClosed(t, answered, "the CLI taking the cancel's answer")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.Equal(t, 1, f.cancelCount(), "the second Ctrl-C sends no cancel")
	assert.Contains(t, out.String(), "cancelling the start of p; cleaning up (Ctrl-C again to stop waiting)\n")
	assert.NotContains(t, out.String(), "FAILED", "the host still runs the step")
	assert.True(t, strings.HasSuffix(out.String(),
		"stopped waiting; the host is still cleaning up p; `devm status` shows when it is done\n"), out.String())
}

// cancelAnswerTaken returns a channel closed once runStart has taken a
// cancel's answer.
func cancelAnswerTaken(t *testing.T) <-chan struct{} {
	t.Helper()
	taken := make(chan struct{})
	var once sync.Once
	orig := afterCancelAnswer
	afterCancelAnswer = func() { once.Do(func() { close(taken) }) }
	t.Cleanup(func() { afterCancelAnswer = orig })
	return taken
}

// A Ctrl-C before the start request is sent ends the command without
// starting anything.
func TestCtrlCBeforeTheRequestStartsNothing(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
	})
	sig := make(chan os.Signal, 1)
	sig <- os.Interrupt

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, sig)
	require.NoError(t, err)
	assert.Equal(t, 130, code)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 0, f.starts, "no start is sent")
	assert.Equal(t, 0, f.cancels)
}

// A Ctrl-C after the request is sent but before the daemon has
// registered the start (its first event) is held, and the cancel goes
// out once the first event arrives. Like the daemon, the fake answers a
// cancel that comes before the first event with 404: such a cancel
// would be lost.
func TestCtrlCBeforeTheFirstEventCancelsOnIt(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	registered, early := false, 0
	cancelledEarly := make(chan struct{}, 1)
	cancelledAfter := make(chan struct{})
	f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		close(requested)
		<-release
		mu.Lock()
		registered = true
		mu.Unlock()
		s.send(stepEvent("starting up"))
		<-cancelledAfter
		s.send(resultEvent(&hostv1.StartResult{
			State: hostv1.StartState_START_STATE_CANCELLED,
			Stage: proto.String("starting up"),
			Error: proto.String("context canceled"),
		}))
	})
	f.onCancel = func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !registered {
			early++
			cancelledEarly <- struct{}{}
			http.Error(w, "no start is running for p", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		close(cancelledAfter)
	}

	out := newFirstCtrlCWriter()
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, requested, "the start request")
	sig <- os.Interrupt
	waitClosed(t, out.shown, "the first Ctrl-C text")
	// Nothing shows that the CLI is holding the cancel, so give a cancel
	// sent at once the time to arrive before the start registers. It
	// only bounds how long a wrong CLI has to be caught; a right one
	// passes however long this is.
	select {
	case <-cancelledEarly:
	case <-time.After(500 * time.Millisecond):
	}
	close(release)

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, early, "no cancel before the daemon registered the start")
	assert.Equal(t, 1, f.cancelCount())
}

// A second Ctrl-C before the daemon has registered the start (no cancel
// sent yet) says nothing is cleaning up: the start may still run.
func TestSecondCtrlCBeforeTheStartIsConfirmed(t *testing.T) {
	requested := make(chan struct{})
	f := startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, _ startStream, r *http.Request) {
		close(requested)
		<-r.Context().Done()
	})

	out := newFirstCtrlCWriter()
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, requested, "the start request")
	sig <- os.Interrupt
	waitClosed(t, out.shown, "the first Ctrl-C text")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.Equal(t, 0, f.cancelCount())
	assert.Equal(t, "cancelling the start of p; cleaning up (Ctrl-C again to stop waiting)\n"+
		"stopped waiting before the start of p was confirmed; `devm status` shows it, `devm stop` cancels it\n", out.String())
}

// The cancel does not hold up the CLI: with the daemon not answering
// it, a second Ctrl-C still stops waiting at once.
func TestSecondCtrlCWhileTheCancelHangs(t *testing.T) {
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, r *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-r.Context().Done()
	})
	f.onCancel = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt
	waitClosed(t, f.cancelled, "the cancel request")
	sig <- os.Interrupt

	select {
	case o := <-done:
		require.NoError(t, o.err)
		assert.Equal(t, 130, o.code)
	case <-time.After(time.Second):
		t.Fatal("the second Ctrl-C waited for the cancel")
	}
}

// A cancel that finds the start already ended says nothing: the
// result, which comes after, tells how the start ended. The fake answers
// the cancel with 404 before it sends the result, as the daemon does
// when the start ends just ahead of the cancel.
func TestCancelOfAnEndedStartIsQuiet(t *testing.T) {
	cancelAnswered := make(chan struct{})
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("ready"))
		close(f.streaming)
		<-cancelAnswered
		s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
	})
	f.onCancel = func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no start is running for p", http.StatusNotFound)
		http.NewResponseController(w).Flush()
		close(cancelAnswered)
	}

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 0, o.code)
	assert.NotContains(t, out.String(), "no start is running")
}

// A second Ctrl-C after the outcome, while the cancel's answer is still
// awaited, stops waiting at once.
func TestSecondCtrlCWhileTheCancelHangsAfterTheOutcome(t *testing.T) {
	resultSent := make(chan struct{})
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-f.cancelled
		s.send(resultEvent(&hostv1.StartResult{
			State: hostv1.StartState_START_STATE_CANCELLED,
			Stage: proto.String("provisioning"),
			Error: proto.String("context canceled"),
		}))
		close(resultSent)
	})
	f.onCancel = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt
	waitClosed(t, resultSent, "the result")
	// Nothing shows that the CLI has taken the outcome and is waiting on
	// the cancel's answer; this only gives it the time to get there. A
	// correct CLI passes however long it is.
	select {
	case o := <-done:
		t.Fatalf("runStart returned before its cancel was answered: %+v", o)
	case <-time.After(500 * time.Millisecond):
	}
	sig <- os.Interrupt

	select {
	case o := <-done:
		require.NoError(t, o.err)
		assert.Equal(t, 130, o.code)
	case <-time.After(time.Second):
		t.Fatal("the second Ctrl-C waited for the cancel")
	}
	assert.True(t, strings.HasSuffix(out.String(),
		"stopped waiting; the start of p may still be running; `devm status` shows it, `devm stop` cancels it\n"), out.String())
}

func TestSecondStartMessage(t *testing.T) {
	startFakeStartDaemon(t, http.StatusConflict, nil)

	var out bytes.Buffer
	code, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.Error(t, err)
	assert.Equal(t, 1, code)
	assert.Equal(t, "a start is already running for p; `devm status` shows its progress, `devm stop` cancels it", err.Error())
	assert.Empty(t, out.String(), "no step was shown, so none is marked failed")
}

// A second Ctrl-C while the cancel's answer is still awaited cannot say
// the host is cleaning up: the cancel may yet fail.
func TestSecondCtrlCWhileTheCancelIsUnanswered(t *testing.T) {
	release := make(chan struct{})
	f := startFakeStartDaemon(t, http.StatusOK, func(f *fakeStartDaemon, s startStream, r *http.Request) {
		s.send(stepEvent("provisioning"))
		close(f.streaming)
		<-r.Context().Done()
	})
	f.onCancel = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	defer close(release)

	out := &syncBuffer{}
	sig := make(chan os.Signal, 1)
	done := runStartAsync(out, sig)
	waitClosed(t, f.streaming, "the start's first event")
	sig <- os.Interrupt
	waitClosed(t, f.cancelled, "the cancel request")
	sig <- os.Interrupt

	o := waitOutcome(t, done)
	require.NoError(t, o.err)
	assert.Equal(t, 130, o.code)
	assert.NotContains(t, out.String(), "FAILED", "the host still runs the step")
	assert.True(t, strings.HasSuffix(out.String(),
		"stopped waiting; the start of p may still be running; `devm status` shows it, `devm stop` cancels it\n"), out.String())
}

// Guest output reaches the terminal with its control and escape
// characters shown, not acted on.
func TestOutputIsTermsafe(t *testing.T) {
	startFakeStartDaemon(t, http.StatusOK, func(_ *fakeStartDaemon, s startStream, _ *http.Request) {
		s.send(lineEvent("apt says \x1b]0;pwned\x07 hi"))
		s.send(warningEvent("bad \x1b[2J"))
		s.send(resultEvent(&hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}))
	})

	var out bytes.Buffer
	_, err := runStart(context.Background(), identity.Prod, startProject, &out, nil)
	require.NoError(t, err)
	assert.Equal(t, `apt says \x1b]0;pwned\x07 hi`+"\n"+`warning: bad \x1b[2J`+"\n", out.String())
}

// A progress line the guest redraws with carriage returns (apt, curl,
// git) shows as successive lines, not as literal \r runs; its other
// control characters are still escaped.
func TestTerminalLines_CarriageReturnProgressShowsAsLines(t *testing.T) {
	var buf bytes.Buffer
	var lines []string
	onLine := terminalLines(&buf, func(line string) { lines = append(lines, line) })
	onLine("\rfetch 10%\rfetch 50%\x1b[K\rfetch 100%\r")
	onLine("")
	onLine("done")

	want := []string{"fetch 10%", `fetch 50%\x1b[K`, "fetch 100%", "", "done"}
	assert.Equal(t, want, lines)
	assert.Equal(t, strings.Join(want, "\n")+"\n", buf.String())
}
