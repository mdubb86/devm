package operator

import (
	"context"
	"fmt"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// fakeHost is a host the operator tests script. Each call is answered
// by what the test set for its method (onAdopt, onSetAddress,
// onReconcile, onAttach, onStart, onPopResult, or relayStub's answer)
// and recorded in order (calls, requests); a call to a method the test
// set nothing for fails the test. Its Watch sends the events the test
// sends, in order. endWatch ends the stream once the events sent before
// it are out, and the events sent after it go to the stream the
// operator's reconnect opens. The host's revision is the test's: each
// publish and gone moves it on by one.
type fakeHost struct {
	*relayStub
	events chan fakeWatchStep

	mu  sync.Mutex
	rev uint64
}

// fakeWatchStep is one step of a fakeHost's Watch: an event to send, or
// the end of the stream.
type fakeWatchStep struct {
	ev  *hostv1.WatchEvent
	end bool
}

// newFakeHost returns a fakeHost failing t on an unexpected call, and a
// client for it.
func newFakeHost(t testing.TB) (*fakeHost, hostv1.HostServiceClient) {
	t.Helper()
	f := &fakeHost{
		relayStub: &relayStub{unexpected: func(method string) { t.Errorf("fakeHost: unexpected %s", path.Base(method)) }},
		events:    make(chan fakeWatchStep, 1024),
	}
	hc, closeHost, err := hostapi.Dial(f)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return f, hc
}

func (f *fakeHost) Watch(_ *hostv1.WatchRequest, stream hostv1.HostService_WatchServer) error {
	for {
		select {
		case step := <-f.events:
			if step.end {
				return nil
			}
			if err := stream.Send(step.ev); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func (f *fakeHost) AdoptProjects(ctx context.Context, req *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
	return stubUnary[*hostv1.AdoptProjectsResponse](ctx, f.relayStub, req)
}

func (f *fakeHost) SetProjectAddress(ctx context.Context, req *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error) {
	return stubUnary[*hostv1.SetProjectAddressResponse](ctx, f.relayStub, req)
}

func (f *fakeHost) PopResult(ctx context.Context, req *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error) {
	return stubUnary[*hostv1.PopResultResponse](ctx, f.relayStub, req)
}

// onUnary has s answer method with fn.
func onUnary[Req, Resp proto.Message](s *relayStub, method string, fn func(context.Context, Req) (Resp, error)) {
	s.set(method, stubAnswer{call: func(ctx context.Context, req proto.Message) (proto.Message, error) {
		resp, err := fn(ctx, req.(Req))
		if err != nil {
			return nil, err
		}
		return resp, nil
	}})
}

func (f *fakeHost) onAdopt(fn func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error)) {
	onUnary(f.relayStub, hostv1.HostService_AdoptProjects_FullMethodName, fn)
}

func (f *fakeHost) onSetAddress(fn func(context.Context, *hostv1.SetProjectAddressRequest) (*hostv1.SetProjectAddressResponse, error)) {
	onUnary(f.relayStub, hostv1.HostService_SetProjectAddress_FullMethodName, fn)
}

func (f *fakeHost) onReconcile(fn func(context.Context, *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error)) {
	onUnary(f.relayStub, hostv1.HostService_ReconcileProject_FullMethodName, fn)
}

func (f *fakeHost) onAttach(fn func(context.Context, *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error)) {
	onUnary(f.relayStub, hostv1.HostService_AttachProject_FullMethodName, fn)
}

func (f *fakeHost) onPopResult(fn func(context.Context, *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error)) {
	onUnary(f.relayStub, hostv1.HostService_PopResult_FullMethodName, fn)
}

// onStart has the host answer StartProject with fn, which sends the
// start's events through send; ctx is the stream's.
func (f *fakeHost) onStart(fn func(ctx context.Context, req *hostv1.StartProjectRequest, send func(*hostv1.StartEvent) error) error) {
	f.set(hostv1.HostService_StartProject_FullMethodName, stubAnswer{serve: func(ctx context.Context, req proto.Message, send func(proto.Message) error) error {
		return fn(ctx, req.(*hostv1.StartProjectRequest), func(ev *hostv1.StartEvent) error { return send(ev) })
	}})
}

// calls are the methods the host was called on so far, in order, by
// name. Watch is not among them.
func (f *fakeHost) calls() []string {
	var out []string
	for _, c := range f.requests() {
		out = append(out, path.Base(c.method))
	}
	return out
}

// requestsTo are the requests method was sent so far, in order.
func requestsTo[Req proto.Message](f *fakeHost, method string) []Req {
	var out []Req
	for _, c := range f.requests() {
		if c.method == method {
			out = append(out, c.req.(Req))
		}
	}
	return out
}

// send has the host's Watch send ev.
func (f *fakeHost) send(ev *hostv1.WatchEvent) {
	f.events <- fakeWatchStep{ev: ev}
}

// endWatch ends the host's Watch stream once the events sent before it
// are out.
func (f *fakeHost) endWatch() {
	f.events <- fakeWatchStep{end: true}
}

// revision is the host's revision.
func (f *fakeHost) revision() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rev
}

// next moves the host's revision on by one and returns it.
func (f *fakeHost) next() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rev++
	return f.rev
}

// publish has the host's Watch send rec as changed at the next
// revision, which it returns.
func (f *fakeHost) publish(rec *hostv1.ProjectRecord) uint64 {
	rec = proto.Clone(rec).(*hostv1.ProjectRecord)
	return f.sendAtNext(func(rev uint64) *hostv1.WatchEvent {
		rec.Revision = rev
		return &hostv1.WatchEvent{Event: &hostv1.WatchEvent_Project{Project: rec}}
	})
}

// gone has the host's Watch send project as gone at the next revision,
// which it returns.
func (f *fakeHost) gone(project string) uint64 {
	return f.sendAtNext(func(rev uint64) *hostv1.WatchEvent {
		return &hostv1.WatchEvent{Event: &hostv1.WatchEvent_ProjectGone{ProjectGone: &hostv1.ProjectGone{Project: project, Revision: rev}}}
	})
}

// sendAtNext moves the host's revision on by one and has its Watch send
// the event at that revision, both under mu, so events from concurrent
// callers queue in revision order. It returns the revision.
func (f *fakeHost) sendAtNext(event func(rev uint64) *hostv1.WatchEvent) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rev++
	f.send(event(f.rev))
	return f.rev
}

// fullState has the host's Watch send recs as its full state, as of the
// host's revision.
func (f *fakeHost) fullState(recs ...*hostv1.ProjectRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range recs {
		f.send(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_Project{Project: rec}})
	}
	f.send(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_Synced{Synced: &hostv1.Synced{Revision: f.rev}}})
}

// failureRecorder is a testing.TB that records each Errorf rather than
// failing the test it wraps.
type failureRecorder struct {
	testing.TB
	mu       sync.Mutex
	failures []string
}

func (r *failureRecorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *failureRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.failures...)
}

// A call to a method the test set no answer for fails the test, naming
// the method, whether it is unary or a stream.
func TestFakeHost_UnsetMethodFailsTheTest(t *testing.T) {
	rec := &failureRecorder{TB: t}
	host, hc := newFakeHost(rec)
	host.onAdopt(func(context.Context, *hostv1.AdoptProjectsRequest) (*hostv1.AdoptProjectsResponse, error) {
		return &hostv1.AdoptProjectsResponse{}, nil
	})

	_, err := hc.AdoptProjects(t.Context(), &hostv1.AdoptProjectsRequest{})
	require.NoError(t, err)
	assert.Empty(t, rec.recorded(), "a call the test answered failed the test")

	_, err = hc.SetProjectAddress(t.Context(), &hostv1.SetProjectAddressRequest{Project: "p", ProjectIp: "127.42.0.1"})
	require.Error(t, err)
	stream, err := hc.StartProject(t.Context(), &hostv1.StartProjectRequest{Project: "p"})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)

	assert.Equal(t, []string{"fakeHost: unexpected SetProjectAddress", "fakeHost: unexpected StartProject"}, rec.recorded())
	assert.Equal(t, []string{"AdoptProjects", "SetProjectAddress", "StartProject"}, host.calls())
}

// The Watch sends what the test sends, in order; an ended stream's
// successor carries on from the events sent after the end.
func TestFakeHost_WatchSendsTheScriptAcrossStreams(t *testing.T) {
	host, hc := newFakeHost(t)
	host.fullState(&hostv1.ProjectRecord{Project: "a"})
	host.publish(&hostv1.ProjectRecord{Project: "a", AddressBound: true})
	host.endWatch()
	host.fullState(&hostv1.ProjectRecord{Project: "b"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// recv reads stream until it ends, or with toSynced until synced.
	recv := func(stream hostv1.HostService_WatchClient, toSynced bool) []string {
		var got []string
		for {
			ev, err := stream.Recv()
			if err != nil {
				return got
			}
			switch e := ev.GetEvent().(type) {
			case *hostv1.WatchEvent_Project:
				got = append(got, fmt.Sprintf("%s@%d bound=%v", e.Project.GetProject(), e.Project.GetRevision(), e.Project.GetAddressBound()))
			case *hostv1.WatchEvent_Synced:
				got = append(got, fmt.Sprintf("synced@%d", e.Synced.GetRevision()))
				if toSynced {
					return got
				}
			}
		}
	}
	first, err := hc.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"a@0 bound=false", "synced@0", "a@1 bound=true"}, recv(first, false))
	second, err := hc.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"b@0 bound=false", "synced@1"}, recv(second, true))
}
