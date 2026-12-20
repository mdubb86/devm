package host

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// popOperatorTimeout is how long a guest's /pop waits for the operator
// to open its URL: under the guest client's 30s, so the guest reads the
// host's answer rather than its own timeout.
const popOperatorTimeout = 25 * time.Second

// popRequests are the guests' pop requests the host has sent its
// watchers and waits on an answer to.
type popRequests struct {
	hub *watchHub
	// timeout is how long ask waits for an answer.
	timeout time.Duration

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan *string
}

func newPopRequests(hub *watchHub) *popRequests {
	return &popRequests{hub: hub, timeout: popOperatorTimeout, waiting: map[uint64]chan *string{}}
}

// ask sends url to every watcher to open and waits for the first
// answer. It fails at once when no watcher is connected, and when the
// answer does not come within the timeout or ctx ends first. Once ask
// returns, the host no longer waits on the request.
func (p *popRequests) ask(ctx context.Context, url string) error {
	answer := make(chan *string, 1)
	p.mu.Lock()
	p.next++
	id := p.next
	p.waiting[id] = answer
	p.mu.Unlock()
	defer p.forget(id)

	if p.hub.send(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_Pop{Pop: &hostv1.PopRequest{Id: id, Url: url}}}) == 0 {
		return errors.New("no devm operator is connected")
	}
	timer := time.NewTimer(p.timeout)
	defer timer.Stop()
	select {
	case openErr := <-answer:
		if openErr != nil {
			return &popOpenError{reason: *openErr}
		}
		return nil
	case <-timer.C:
		return fmt.Errorf("the devm operator did not answer within %s", p.timeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// popOpenError is the operator's answer that its open failed.
type popOpenError struct{ reason string }

func (e *popOpenError) Error() string { return "open failed: " + e.reason }

func (p *popRequests) forget(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.waiting, id)
}

// answer hands openErr, nil for a URL that opened, to the request id
// and forgets it. It reports false when the host no longer waits on id.
func (p *popRequests) answer(id uint64, openErr *string) bool {
	p.mu.Lock()
	ch, ok := p.waiting[id]
	delete(p.waiting, id)
	p.mu.Unlock()
	if ok {
		ch <- openErr
	}
	return ok
}

// PopResult answers the pop request id with how its open went.
func (s *hostService) PopResult(_ context.Context, req *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error) {
	if !s.pops.answer(req.GetId(), req.Error) {
		return nil, status.Errorf(codes.NotFound, "the host no longer waits on pop %d", req.GetId())
	}
	return &hostv1.PopResultResponse{}, nil
}
