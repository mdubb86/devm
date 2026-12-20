package client

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// answering is a daemon that answers every request with code and body.
func answering(t *testing.T, code int, body string) *Client {
	t.Helper()
	return fakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
}

// streaming is a daemon that answers every request with a relayed
// stream of events, one protojson line each.
func streaming(t *testing.T, events ...proto.Message) *Client {
	t.Helper()
	return fakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, ev := range events {
			line, err := protojson.Marshal(ev)
			if err != nil {
				panic(err)
			}
			_, _ = w.Write(append(line, '\n'))
		}
	})
}

// A refusal is the daemon's text, byte for byte.
func TestPostProto_409IsTheRefusalVerbatim(t *testing.T) {
	const text = "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry"
	err := answering(t, http.StatusConflict, text).postProto(context.Background(), "/test/route", &hostv1.CancelStartRequest{Project: "p"}, &hostv1.CancelStartResponse{})
	var refusal *HostRefusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, text, refusal.Text)
	assert.Equal(t, text, err.Error())
}

func TestPostProto_400IsInvalidArgument(t *testing.T) {
	err := answering(t, http.StatusBadRequest, `invalid project id ""`).postProto(context.Background(), "/test/route", &hostv1.CancelStartRequest{}, &hostv1.CancelStartResponse{})
	var invalid *HostInvalidArgument
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, `invalid project id ""`, invalid.Text)
	assert.Equal(t, `invalid project id ""`, err.Error())
}

func TestPostProto_404IsNotFound(t *testing.T) {
	err := answering(t, http.StatusNotFound, "no start is running for p").postProto(context.Background(), "/test/route", &hostv1.CancelStartRequest{Project: "p"}, &hostv1.CancelStartResponse{})
	var notFound *HostNotFound
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "no start is running for p", notFound.Text)
}

func TestPostProto_OtherStatusNamesRouteAndStatus(t *testing.T) {
	err := answering(t, http.StatusInternalServerError, "the disk is full\n").postProto(context.Background(), "/test/route", &hostv1.CancelStartRequest{Project: "p"}, &hostv1.CancelStartResponse{})
	assert.EqualError(t, err, "test/route: status 500: the disk is full")
}

func TestPostProto_DecodesTheAnswer(t *testing.T) {
	got := &hostv1.ProjectsBusyResponse{}
	require.NoError(t, answering(t, http.StatusOK, `{"starting":["p"]}`).postProto(context.Background(), "/test/route", &hostv1.CancelStartRequest{Project: "p"}, got))
	assert.Equal(t, []string{"p"}, got.GetStarting())
}

// A failure event after the first event is typed as the same failure
// answered before any event would be, with the daemon's text.
func TestPostProtoStream_FailureEventKeepsItsStatus(t *testing.T) {
	waiting := &hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Waiting{Waiting: &hostv1.Waiting{Text: "p is busy"}}}
	failure := func(code int32, text string) *hostv1.RunFunctionEvent {
		return &hostv1.RunFunctionEvent{Event: &hostv1.RunFunctionEvent_Failure{Failure: &hostv1.RelayFailure{HttpStatus: code, Text: text}}}
	}
	for name, tc := range map[string]struct {
		failed *hostv1.RunFunctionEvent
		check  func(t *testing.T, err error)
	}{
		"refusal": {failure(http.StatusConflict, multiLineRefusal), func(t *testing.T, err error) {
			var refusal *HostRefusal
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, multiLineRefusal, refusal.Text)
		}},
		"not found": {failure(http.StatusNotFound, `function "x" not found`), func(t *testing.T, err error) {
			var notFound *HostNotFound
			require.ErrorAs(t, err, &notFound)
			assert.Equal(t, `function "x" not found`, notFound.Text)
		}},
		"failure": {failure(http.StatusInternalServerError, "the disk is gone"), func(t *testing.T, err error) {
			assert.EqualError(t, err, "test/stream: status 500: the disk is gone")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := streaming(t, waiting, tc.failed)
			var waited []string
			err := postProtoStream(context.Background(), c, "/test/stream", &hostv1.RunFunctionRequest{},
				func() *hostv1.RunFunctionEvent { return &hostv1.RunFunctionEvent{} },
				func(ev *hostv1.RunFunctionEvent) (bool, error) {
					waited = append(waited, ev.GetWaiting().GetText())
					return ev.GetResult() != nil, nil
				})
			assert.Equal(t, []string{"p is busy"}, waited)
			tc.check(t, err)
		})
	}
}

// multiLineRefusal is a refusal of two lines, as approve's are.
const multiLineRefusal = "devm.yaml has changed since it was last approved.\nRun `devm approve` in this terminal."

// A start or stop that fails after its first event says why with the
// daemon's text as it is, every line of it, and that it may run on.
func TestStartAndStop_KeepAMultiLineFailure(t *testing.T) {
	refused := &hostv1.RelayFailure{HttpStatus: http.StatusConflict, Text: multiLineRefusal}

	c := streaming(t,
		&hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}},
		&hostv1.StartEvent{Event: &hostv1.StartEvent_Failure{Failure: refused}})
	_, err := c.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "p"}, func(*hostv1.StartEvent) {})
	require.EqualError(t, err, multiLineRefusal+"; "+startMayStillRun)

	c = streaming(t,
		&hostv1.StopEvent{Event: &hostv1.StopEvent_Step{Step: &hostv1.Step{Label: "stop"}}},
		&hostv1.StopEvent{Event: &hostv1.StopEvent_Failure{Failure: refused}})
	_, err = c.StopProject(context.Background(), &hostv1.StopProjectRequest{Project: "p"}, func(*hostv1.StopEvent) {})
	require.EqualError(t, err, multiLineRefusal+"; "+stopMayStillRun)
}

// Events that end without a result leave a start that may run on.
func TestStartProject_EventsEndingEarlyMayStillRun(t *testing.T) {
	c := streaming(t, &hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "boot"}}})
	_, err := c.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "p"}, func(*hostv1.StartEvent) {})
	assert.EqualError(t, err, "project/start: the events ended without a result; "+startMayStillRun)
}
