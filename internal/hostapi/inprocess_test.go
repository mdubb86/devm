package hostapi

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

type fakeHost struct {
	hostv1.UnimplementedHostServiceServer
	events     []*hostv1.StartEvent
	cancelled  chan string
	streamDone chan struct{}
}

func (f *fakeHost) StartProject(_ *hostv1.StartProjectRequest, stream hostv1.HostService_StartProjectServer) error {
	for _, ev := range f.events {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	if f.streamDone != nil {
		<-stream.Context().Done()
		close(f.streamDone)
	}
	return nil
}

func (f *fakeHost) CancelStart(_ context.Context, req *hostv1.CancelStartRequest) (*hostv1.CancelStartResponse, error) {
	f.cancelled <- req.GetProject()
	return &hostv1.CancelStartResponse{}, nil
}

func dial(t *testing.T, srv hostv1.HostServiceServer) hostv1.HostServiceClient {
	t.Helper()
	client, closeFn, err := Dial(srv)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFn(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return client
}

func TestDialStreamsEvents(t *testing.T) {
	want := []*hostv1.StartEvent{
		{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "a"}}},
		{Event: &hostv1.StartEvent_Line{Line: &hostv1.OutputLine{Text: "x"}}},
		{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: hostv1.StartState_START_STATE_SUCCEEDED}}},
	}
	client := dial(t, &fakeHost{events: want})

	stream, err := client.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: "p1"})
	if err != nil {
		t.Fatalf("StartProject: %v", err)
	}
	for i, w := range want {
		got, err := stream.Recv()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if !proto.Equal(got, w) {
			t.Fatalf("event %d: got %v, want %v", i, got, w)
		}
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after last event: got %v, want io.EOF", err)
	}
}

func TestDialCancelReachesServer(t *testing.T) {
	fake := &fakeHost{cancelled: make(chan string, 1)}
	client := dial(t, fake)

	if _, err := client.CancelStart(context.Background(), &hostv1.CancelStartRequest{Project: "p1"}); err != nil {
		t.Fatalf("CancelStart: %v", err)
	}
	if got := <-fake.cancelled; got != "p1" {
		t.Fatalf("server saw project %q, want %q", got, "p1")
	}
}

func TestDialClientCancelEndsServerContext(t *testing.T) {
	fake := &fakeHost{
		events:     []*hostv1.StartEvent{{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "a"}}}},
		streamDone: make(chan struct{}),
	}
	client := dial(t, fake)

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := client.StartProject(ctx, &hostv1.StartProjectRequest{Project: "p1"})
	if err != nil {
		t.Fatalf("StartProject: %v", err)
	}
	// Receiving the first event proves the server handler is running before
	// the cancel, so the cancel is what ends its context.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first event: %v", err)
	}
	cancel()

	select {
	case <-fake.streamDone:
	case <-time.After(time.Second):
		t.Fatal("server stream context still open 1s after the client cancelled")
	}
}

// Closing straight after Dial can stop the server before its serve loop has
// started; that must still be a clean close.
func TestDialCloseBeforeAnyRPC(t *testing.T) {
	_, closeFn, err := Dial(&fakeHost{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
