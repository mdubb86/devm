// Package daemon is the devm daemon's composition root: it builds the
// host half (internal/host) and the operator half
// (internal/operator), joins them over the in-process host API, and
// runs both halves' goroutines until the daemon stops.
package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/oklog/run"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/wire"
)

// StateWatchdogInterval is the state watchdog's tick: how often every check
// re-reads ground truth.
const StateWatchdogInterval = 60 * time.Second

// RunService builds the daemon's two halves, the host and the operator,
// composes their goroutines into an oklog/run group and blocks until
// any actor returns.
//
// cfg is the daemon's compile-time identity (TLD, runtime dir, pool
// range, CA CN, base image name — prod vs. e2e). build is the
// daemon's build identity, reported via /version. ctx is the
// shutdown signal: cancel it and every actor stops.
func RunService(ctx context.Context, cfg identity.Config, build wire.Build) error {
	if err := cfg.EnsureRuntimeDir(); err != nil {
		return fmt.Errorf("ensure runtime dir: %w", err)
	}
	return runDaemon(ctx,
		&daemonHost{cfg: cfg, buildInfo: build},
		&daemonOperator{cfg: cfg, buildInfo: build})
}

// hostHalf is the host as runDaemon drives it: built first, then served
// to the operator over an in-process connection (dial, whose close
// stops it), then run once the operator has synced.
type hostHalf interface {
	build(ctx context.Context) error
	dial() (client hostv1.HostServiceClient, closeHost func() error, err error)
	Actors() []host.Actor
	StopAll()
}

// operatorHalf is the operator as runDaemon drives it: built on the
// host's client, adopted, synced, then run.
type operatorHalf interface {
	build(hostClient hostv1.HostServiceClient) error
	Adopt(ctx context.Context) error
	Sync(ctx context.Context) (stop func(), err error)
	Actors(ctx context.Context) []operator.Actor
	StopAll()
}

// runDaemon runs the daemon's halves until ctx ends or any actor
// returns. The host is built in full before the operator reaches it.
// The operator adopts (the host's adopt runs inside it) and its view
// holds the host's full state before any actor starts: nothing is
// served before then. On exit the browser listeners close, then the
// host's; then the view stops and the host's connection closes last.
func runDaemon(ctx context.Context, hostSide hostHalf, op operatorHalf) error {
	if err := hostSide.build(ctx); err != nil {
		return err
	}
	hostClient, closeHost, err := hostSide.dial()
	if err != nil {
		return fmt.Errorf("host api: %w", err)
	}
	defer func() {
		if err := closeHost(); err != nil {
			daemonlog.Errorf(ctx, "host api: %v", err)
		}
	}()

	if err := op.build(hostClient); err != nil {
		return err
	}
	if err := op.Adopt(ctx); err != nil {
		return err
	}
	stopView, err := op.Sync(ctx)
	if err != nil {
		return err
	}
	defer stopView()

	var g run.Group
	for _, a := range op.Actors(ctx) {
		g.Add(a.Run, a.Interrupt)
	}
	for _, a := range hostSide.Actors() {
		g.Add(a.Run, a.Interrupt)
	}

	// Context-cancel actor: when ctx is cancelled (parent signal),
	// the group returns. Also closes every project's listeners, the
	// operator's and the host's, so a graceful daemon exit doesn't leak
	// bound ports.
	{
		ctxCancel := make(chan struct{})
		g.Add(func() error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ctxCancel:
				return nil
			}
		}, func(error) {
			close(ctxCancel)
			op.StopAll()
			hostSide.StopAll()
		})
	}

	return g.Run()
}

// daemonHost is the daemon's Host, built by runDaemon.
type daemonHost struct {
	cfg       identity.Config
	buildInfo wire.Build
	*host.Host
}

func (h *daemonHost) build(ctx context.Context) error {
	built, err := host.NewHost(ctx, h.cfg, h.buildInfo, StateWatchdogInterval)
	if err != nil {
		return err
	}
	h.Host = built
	return nil
}

func (h *daemonHost) dial() (hostv1.HostServiceClient, func() error, error) {
	return host.Dial(h.Service())
}

// daemonOperator is the daemon's Operator, built by runDaemon.
type daemonOperator struct {
	cfg       identity.Config
	buildInfo wire.Build
	*operator.Operator
}

func (o *daemonOperator) build(hostClient hostv1.HostServiceClient) error {
	op, err := operator.New(o.cfg, o.buildInfo, hostClient, StateWatchdogInterval)
	if err != nil {
		return err
	}
	o.Operator = op
	return nil
}
