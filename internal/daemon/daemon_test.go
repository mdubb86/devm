package daemon

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/operator"
)

// orderLog records the daemon's steps across both halves, in the order
// they ran.
type orderLog struct {
	mu    sync.Mutex
	steps []string
}

func (l *orderLog) add(step string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, step)
}

func (l *orderLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.steps...)
}

// blockingActor records that it started, tells started when it has
// room, and runs until interrupted. operator.Actor has the same
// fields, so an operator actor is a conversion of one.
func blockingActor(log *orderLog, name string, started chan<- struct{}) host.Actor {
	stop := make(chan struct{})
	var once sync.Once
	return host.Actor{
		Run: func() error {
			log.add(name)
			select {
			case started <- struct{}{}:
			default:
			}
			<-stop
			return nil
		},
		Interrupt: func(error) { once.Do(func() { close(stop) }) },
	}
}

type orderHost struct {
	log     *orderLog
	started chan<- struct{}
}

func (h *orderHost) build(context.Context) error { h.log.add("host built"); return nil }

func (h *orderHost) dial() (hostv1.HostServiceClient, func() error, error) {
	h.log.add("dial")
	return nil, func() error { h.log.add("close host"); return nil }, nil
}

func (h *orderHost) Actors() []host.Actor {
	return []host.Actor{blockingActor(h.log, "host actor", h.started)}
}

func (h *orderHost) StopAll() { h.log.add("host stopAll") }

type orderOperator struct {
	log      *orderLog
	started  chan<- struct{}
	adoptErr error
}

func (o *orderOperator) build(hostv1.HostServiceClient) error {
	o.log.add("operator built")
	return nil
}

func (o *orderOperator) Adopt(context.Context) error {
	o.log.add("adopt")
	return o.adoptErr
}

func (o *orderOperator) Sync(context.Context) (func(), error) {
	o.log.add("sync")
	return func() { o.log.add("stop view") }, nil
}

func (o *orderOperator) Actors(context.Context) []operator.Actor {
	return []operator.Actor{
		operator.Actor(blockingActor(o.log, "operator actor 1", o.started)),
		operator.Actor(blockingActor(o.log, "operator actor 2", o.started)),
	}
}

func (o *orderOperator) StopAll() { o.log.add("operator stopAll") }

func TestRunService_Order(t *testing.T) {
	log := &orderLog{}
	started := make(chan struct{}, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan error, 1)
	go func() {
		ran <- runDaemon(ctx, &orderHost{log: log, started: started}, &orderOperator{log: log, started: started})
	}()
	for range 3 {
		<-started
	}
	cancel()
	err := <-ran

	require.ErrorIs(t, err, context.Canceled)
	steps := log.list()
	require.Len(t, steps, 12, "steps: %v", steps)
	assert.Equal(t, []string{"host built", "dial", "operator built", "adopt", "sync"}, steps[:5])
	assert.ElementsMatch(t, []string{"operator actor 1", "operator actor 2", "host actor"}, steps[5:8], "the actors start together, after the sync")
	assert.Equal(t, []string{"operator stopAll", "host stopAll", "stop view", "close host"}, steps[8:])
}

func TestRunService_Order_FailedAdoptStopsStartup(t *testing.T) {
	log := &orderLog{}
	started := make(chan struct{}, 3)
	adoptErr := errors.New("adopt refused")
	// Already cancelled: a startup that wrongly went on past the adopt
	// would still return, and fail the assertions below.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := runDaemon(ctx, &orderHost{log: log, started: started}, &orderOperator{log: log, started: started, adoptErr: adoptErr})

	require.ErrorIs(t, err, adoptErr)
	assert.Equal(t, []string{"host built", "dial", "operator built", "adopt", "close host"}, log.list(),
		"no sync or actor runs after a failed adopt")
}
