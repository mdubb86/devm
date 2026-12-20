package operator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// The CLI's preview, stop and cancel reach the host over the daemon
// socket: events arrive in order with the result last, and a refusal
// is a result.
func TestStopRelay_PreviewStopCancel(t *testing.T) {
	stub := &relayStub{}
	_, cl := serveRelayStub(t, stub)
	step := func(label string) proto.Message {
		return &hostv1.StopEvent{Event: &hostv1.StopEvent_Step{Step: &hostv1.Step{Label: label}}}
	}

	stub.answer(hostv1.HostService_StopPreview_FullMethodName, &hostv1.StopPreviewResponse{}, nil)
	preview, err := cl.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: "proj", Destroy: true})
	require.NoError(t, err)
	assert.Nil(t, preview.Refusal)

	stub.answerStream(hostv1.HostService_StopProject_FullMethodName, nil,
		step("stopping the vm"), step("deleting the vm"),
		&hostv1.StopEvent{Event: &hostv1.StopEvent_Result{Result: &hostv1.StopResult{
			State: hostv1.StopState_STOP_STATE_SUCCEEDED, StepsDone: []string{"stopping the vm", "deleting the vm"},
		}}})
	var steps []string
	res, err := cl.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: "proj", Destroy: true}, func(ev *hostv1.StopEvent) {
		if s := ev.GetStep(); s != nil {
			steps = append(steps, s.GetLabel())
		}
	})
	require.NoError(t, err)
	assert.Equal(t, hostv1.StopState_STOP_STATE_SUCCEEDED, res.GetState(), res.GetError())
	assert.Equal(t, []string{"stopping the vm", "deleting the vm"}, steps)
	assert.Equal(t, []string{"stopping the vm", "deleting the vm"}, res.GetStepsDone())

	stub.answer(hostv1.HostService_CancelStop_FullMethodName, nil, status.Error(codes.NotFound, "no stop is running for proj"))
	err = cl.CancelStop(t.Context(), "proj")
	var notFound *client.HostNotFound
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "no stop is running for proj", notFound.Text)

	const refusal = "a stop is running for proj; wait for it to finish, then retry"
	stub.answerStream(hostv1.HostService_StopProject_FullMethodName, nil,
		&hostv1.StopEvent{Event: &hostv1.StopEvent_Result{Result: &hostv1.StopResult{State: hostv1.StopState_STOP_STATE_REFUSED, Error: proto.String(refusal)}}})
	res, err = cl.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: "proj"}, func(*hostv1.StopEvent) {})
	require.NoError(t, err)
	assert.Equal(t, hostv1.StopState_STOP_STATE_REFUSED, res.GetState())
	assert.Equal(t, refusal, res.GetError())

	stub.answer(hostv1.HostService_CancelStop_FullMethodName, &hostv1.CancelStopResponse{}, nil)
	require.NoError(t, cl.CancelStop(t.Context(), "proj"))

	var methods []string
	for _, call := range stub.requests() {
		methods = append(methods, call.method)
	}
	assert.Equal(t, []string{
		hostv1.HostService_StopPreview_FullMethodName,
		hostv1.HostService_StopProject_FullMethodName,
		hostv1.HostService_CancelStop_FullMethodName,
		hostv1.HostService_StopProject_FullMethodName,
		hostv1.HostService_CancelStop_FullMethodName,
	}, methods)
}

// A project name the host rejects is a 400 carrying its reason.
func TestStopRelay_InvalidProjectIs400(t *testing.T) {
	const text = `invalid project name "p,x": "p,x" must be letters, digits, '-', '_' or '.', starting and ending with a letter or digit`
	stub := &relayStub{}
	stub.answerStream(hostv1.HostService_StopProject_FullMethodName, status.Error(codes.InvalidArgument, text))
	stub.answer(hostv1.HostService_StopPreview_FullMethodName, nil, status.Error(codes.InvalidArgument, text))
	_, cl := serveRelayStub(t, stub)

	_, err := cl.StopProject(t.Context(), &hostv1.StopProjectRequest{Project: "p,x"}, func(*hostv1.StopEvent) {
		t.Error("no event for a rejected stop")
	})
	var invalid *client.HostInvalidArgument
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, text, err.Error())

	_, err = cl.StopPreview(t.Context(), &hostv1.StopPreviewRequest{Project: "p,x"})
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, text, err.Error())
}
