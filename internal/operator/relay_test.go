package operator

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// rawRequest sends method to path on the daemon socket, with body as
// JSON when it is non-nil, and returns the answer as the daemon wrote
// it.
func rawRequest(ctx context.Context, socket, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	return hc.Do(req)
}

// rawAnswer is the status and body of a raw request's answer.
func rawAnswer(t *testing.T, socket, method, path string, body []byte) (int, string) {
	t.Helper()
	resp, err := rawRequest(context.Background(), socket, method, path, body)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(got)
}

// relayTestSocket serves h on a fresh unix socket and returns its path.
func relayTestSocket(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sapi-relay-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// unaryRelaySocket serves a relayUnary whose host call answers err.
func unaryRelaySocket(t *testing.T, err error) string {
	t.Helper()
	return relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayUnary(w, r, "test/route",
			func() *hostv1.CancelStartRequest { return &hostv1.CancelStartRequest{} },
			func(context.Context, *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
				if err != nil {
					return nil, err
				}
				return &hostv1.CancelStartResponse{}, nil
			})
	})
}

// A CLI that goes away mid-call is an expected case: the daemon notes
// it, never logging it as a failure.
func TestUnaryRelay_CLIGoneIsNotAFailure(t *testing.T) {
	logged := captureDaemonErrors(t)
	called, answered := make(chan struct{}), make(chan struct{})
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(answered)
		relayUnary(w, r, "test/route",
			func() *hostv1.CancelStartRequest { return &hostv1.CancelStartRequest{} },
			func(ctx context.Context, _ *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
				close(called)
				<-ctx.Done()
				return nil, status.FromContextError(ctx.Err()).Err()
			})
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-called
		cancel()
	}()
	_, err := rawRequest(ctx, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	require.ErrorIs(t, err, context.Canceled)
	<-answered
	assert.Empty(t, logged.String())
}

// A refusal reaches the CLI as the host's text, byte for byte: no
// status code, no route, no trailing newline.
func TestUnaryRelay_PreconditionIsVerbatim409(t *testing.T) {
	const text = "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry"
	sock := unaryRelaySocket(t, status.Error(codes.FailedPrecondition, text))

	code, body := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, text, body)
}

func TestUnaryRelay_InvalidArgument400(t *testing.T) {
	sock := unaryRelaySocket(t, status.Error(codes.InvalidArgument, `invalid project id ""`))

	code, body := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{}`))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, `invalid project id ""`, body)
}

func TestUnaryRelay_NotFound404(t *testing.T) {
	sock := unaryRelaySocket(t, status.Error(codes.NotFound, "no start is running for p"))

	code, body := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "no start is running for p", body)
}

func TestUnaryRelay_OtherFailure500(t *testing.T) {
	sock := unaryRelaySocket(t, status.Error(codes.Internal, "the disk is full"))

	code, body := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Contains(t, body, "the disk is full")
}

func TestUnaryRelay_AnswersTheHostsResponse(t *testing.T) {
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayUnary(w, r, "test/route",
			func() *hostv1.CancelStartRequest { return &hostv1.CancelStartRequest{} },
			func(_ context.Context, req *hostv1.CancelStartRequest) (*hostv1.ProjectsBusyResponse, error) {
				return &hostv1.ProjectsBusyResponse{Starting: []string{req.GetProject()}}, nil
			})
	})
	code, body := rawAnswer(t, sock, http.MethodPost, "/test/route", []byte(`{"project":"p"}`))
	require.Equal(t, http.StatusOK, code)
	got := &hostv1.ProjectsBusyResponse{}
	require.NoError(t, protojson.Unmarshal([]byte(body), got))
	assert.Equal(t, []string{"p"}, got.GetStarting())
}

func TestUnaryRelay_PostOnly(t *testing.T) {
	sock := unaryRelaySocket(t, nil)
	code, _ := rawAnswer(t, sock, http.MethodGet, "/test/route", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, code)
}

// streamEvents reads a relayed stream's 200 answer as its events.
func streamEvents[Ev proto.Message](t *testing.T, socket string, newEv func() Ev) []Ev {
	t.Helper()
	resp, err := rawRequest(context.Background(), socket, http.MethodPost, "/test/stream", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	var got []Ev
	for sc.Scan() {
		ev := newEv()
		require.NoError(t, protojson.Unmarshal(sc.Bytes(), ev))
		got = append(got, ev)
	}
	require.NoError(t, sc.Err())
	return got
}

// A stream the host ends before its last event reaches the CLI as the
// events sent so far and a last one, the relay's failure, with the
// host's reason.
func TestStreamRelay_FailureEventOnEarlyEnd(t *testing.T) {
	events := []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
	}
	done := make(chan struct{})
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		i := 0
		relayStream(w, r, "test/stream", "p",
			func() (*hostv1.StartEvent, error) {
				if i < len(events) {
					i++
					return events[i-1], nil
				}
				return nil, status.Error(codes.Internal, "the guest exploded")
			},
			func(ev *hostv1.StartEvent) bool { return ev.GetResult() != nil },
			startFailure, done)
	})

	got := streamEvents(t, sock, func() *hostv1.StartEvent { return &hostv1.StartEvent{} })
	require.Len(t, got, 2)
	assert.Equal(t, "boot", got[0].GetStep().GetLabel())
	assert.True(t, proto.Equal(&hostv1.RelayFailure{HttpStatus: http.StatusInternalServerError, Text: "the guest exploded"}, got[1].GetFailure()), "%v", got[1])
}

// startFailure is a start stream's relay failure event.
func startFailure(f *hostv1.RelayFailure) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Failure{Failure: f}}
}

// A stream the host refuses before its first event is answered by the
// refusal's status, as a unary call is.
func TestStreamRelay_FirstReceiveRefusalIs409(t *testing.T) {
	const text = "a start is already running for p"
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayStream(w, r, "test/stream", "p",
			func() (*hostv1.StartEvent, error) { return nil, status.Error(codes.FailedPrecondition, text) },
			func(*hostv1.StartEvent) bool { return true },
			startFailure, make(chan struct{}))
	})
	code, body := rawAnswer(t, sock, http.MethodPost, "/test/stream", nil)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, text, body)
}

// A stream that ends with no event at all is a host failure.
func TestStreamRelay_EOFBeforeTheFirstEventIs500(t *testing.T) {
	sock := relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		relayStream(w, r, "test/stream", "p",
			func() (*hostv1.StartEvent, error) { return nil, io.EOF },
			func(*hostv1.StartEvent) bool { return true },
			startFailure, make(chan struct{}))
	})
	code, body := rawAnswer(t, sock, http.MethodPost, "/test/stream", nil)
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Contains(t, body, "without an event")
}

// A failure that ends a stream after its first event is relayed with
// the status it would have had had it come first, and the host's text.
func TestStreamRelay_MidStreamFailureKeepsItsStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want *hostv1.RelayFailure
	}{
		"refusal":   {status.Error(codes.FailedPrecondition, multiLineRefusal), &hostv1.RelayFailure{HttpStatus: http.StatusConflict, Text: multiLineRefusal}},
		"not found": {status.Error(codes.NotFound, `function "x" not found`), &hostv1.RelayFailure{HttpStatus: http.StatusNotFound, Text: `function "x" not found`}},
		"failure":   {status.Error(codes.Internal, "the disk is gone"), &hostv1.RelayFailure{HttpStatus: http.StatusInternalServerError, Text: "the disk is gone"}},
	} {
		t.Run(name, func(t *testing.T) {
			sock := midStreamFailure(t, "test/stream",
				&hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Waiting{Waiting: &hostv1.Waiting{Text: "p is busy"}}},
				func(ev *hostv1.RunFunctionEvent) bool { return ev.GetResult() != nil },
				func(f *hostv1.RelayFailure) *hostv1.RunFunctionEvent {
					return &hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Failure{Failure: f}}
				}, tc.err)
			got := streamEvents(t, sock, func() *hostv1.RunFunctionEvent { return &hostv1.RunFunctionEvent{} })
			require.Len(t, got, 2)
			assert.Equal(t, "p is busy", got[0].GetWaiting().GetText())
			assert.True(t, proto.Equal(tc.want, got[1].GetFailure()), "%v", got[1])
		})
	}
}

// multiLineRefusal is a refusal of two lines, as approve's are.
const multiLineRefusal = "devm.yaml has changed since it was last approved.\nRun `devm approve` in this terminal."

// midStreamFailure serves, on a test socket, a relayed stream whose
// host sends first and then fails with err.
func midStreamFailure[Ev wire.RelayEvent](t *testing.T, route string, first Ev, isLast func(Ev) bool, failed func(*hostv1.RelayFailure) Ev, err error) string {
	t.Helper()
	return relayTestSocket(t, func(w http.ResponseWriter, r *http.Request) {
		sent := false
		relayStream(w, r, route, "p",
			func() (Ev, error) {
				if !sent {
					sent = true
					return first, nil
				}
				var none Ev
				return none, err
			},
			isLast, failed, make(chan struct{}))
	})
}

// A start or stop that fails after its first event reaches the client
// as the refusal it is, with the host's text as it is, every line of it.
func TestStartAndStopStreams_KeepAMultiLineFailure(t *testing.T) {
	failure := status.Error(codes.FailedPrecondition, multiLineRefusal)

	sock := midStreamFailure(t, "project/start", &hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
		func(ev *hostv1.StartEvent) bool { return ev.GetResult() != nil }, startFailure, failure)
	_, err := client.NewWithSocket(sock).StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "p"}, func(*hostv1.StartEvent) {})
	var refusal *client.HostRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, multiLineRefusal, refusal.Text)
	assert.True(t, strings.HasPrefix(err.Error(), multiLineRefusal+"; "), err.Error())

	sock = midStreamFailure(t, "project/stop", &hostv1.StopEvent{Event: &hostv1.StopEvent_Step{Step: &hostv1.Step{Label: "stop"}}},
		func(ev *hostv1.StopEvent) bool { return ev.GetResult() != nil },
		func(f *hostv1.RelayFailure) *hostv1.StopEvent {
			return &hostv1.StopEvent{Event: &hostv1.StopEvent_Failure{Failure: f}}
		}, failure)
	_, err = client.NewWithSocket(sock).StopProject(context.Background(), &hostv1.StopProjectRequest{Project: "p"}, func(*hostv1.StopEvent) {})
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, multiLineRefusal, refusal.Text)
	assert.True(t, strings.HasPrefix(err.Error(), multiLineRefusal+"; "), err.Error())
}
