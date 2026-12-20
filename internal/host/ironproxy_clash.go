package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/supervisor"
	"github.com/mdubb86/devm/internal/wire"
)

// ironProxyListenerHeld is the probe findIronProxyPortClash runs on each
// listener; tests replace it.
var ironProxyListenerHeld = listenerHeld

// listenerHeld reports whether another process holds l's address on l's
// protocol: binding it fails with EADDRINUSE. Any other bind failure is
// an error.
func listenerHeld(l ironProxyListener) (bool, error) {
	var err error
	switch l.Proto {
	case "tcp":
		var ln net.Listener
		if ln, err = net.Listen("tcp", l.Addr); err == nil {
			return false, ln.Close()
		}
	case "udp":
		var pc net.PacketConn
		if pc, err = net.ListenPacket("udp", l.Addr); err == nil {
			return false, pc.Close()
		}
	default:
		return false, fmt.Errorf("probe %s: unknown protocol %q", l, l.Proto)
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return true, nil
	}
	return false, fmt.Errorf("probe %s: %w", l, err)
}

// clashProbeLocks holds a mutex per project: a probe binds each address
// briefly, so a second probe of the same ports running at once would
// read that bind as a clash.
var clashProbeLocks sync.Map

// findIronProxyPortClash returns the first of projectID's iron-proxy
// listen addresses in c that another process holds, or nil when all are
// free. It is meaningful only while that iron-proxy is not running, when
// nothing of its own holds them.
func findIronProxyPortClash(projectID string, c IronProxyConfig) (*wire.IronProxyPortClash, error) {
	mu, _ := clashProbeLocks.LoadOrStore(projectID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	for _, l := range c.listeners() {
		held, err := ironProxyListenerHeld(l)
		if err != nil {
			return nil, err
		}
		if held {
			return &wire.IronProxyPortClash{Listener: l.Name, Proto: l.Proto, Addr: l.Addr, SeenAt: time.Now()}, nil
		}
	}
	return nil, nil
}

// ironProxyPortClashError is an iron-proxy that could not run because
// another process holds one of its listen addresses. Cause, when not
// nil, is the spawn error the clash explains.
type ironProxyPortClashError struct {
	Clash wire.IronProxyPortClash
	Cause error
}

// e2e/test_iron_proxy_apply_port_squat.py matches this message.
func (e *ironProxyPortClashError) Error() string {
	msg := fmt.Sprintf("iron-proxy exited after spawn: %s is in use by another process; `devm stop && devm start` picks new ports", e.Clash)
	if e.Cause != nil {
		msg += fmt.Sprintf(" (%v)", e.Cause)
	}
	return msg
}

func (e *ironProxyPortClashError) Unwrap() error { return e.Cause }

// ironProxyClashStore holds each project's recorded port clash. A
// project's record is set when a clash is detected (its iron-proxy's
// exit, or the heal), and cleared when its iron-proxy next proves ready,
// when a probe after it went down finds every port free
// (recordClashProbe), and when the project is stopped.
type ironProxyClashStore struct {
	mu sync.Mutex
	m  map[string]wire.IronProxyPortClash
}

var ironProxyClashes = &ironProxyClashStore{m: map[string]wire.IronProxyPortClash{}}

// record sets projectID's clash and logs it, once per clash: the same
// address and protocol seen again keeps the first record and logs
// nothing. It returns the record it holds.
func (s *ironProxyClashStore) record(projectID string, c wire.IronProxyPortClash) wire.IronProxyPortClash {
	s.mu.Lock()
	prev, ok := s.m[projectID]
	if ok && prev.Addr == c.Addr && prev.Proto == c.Proto {
		s.mu.Unlock()
		return prev
	}
	s.m[projectID] = c
	s.mu.Unlock()
	daemonlog.Errorf(daemonlog.WithProject(context.Background(), projectID), "iron-proxy: %s: %s in use by another process; not restarting — devm stop && devm start picks new ports", projectID, c)
	return c
}

func (s *ironProxyClashStore) get(projectID string) (wire.IronProxyPortClash, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.m[projectID]
	return c, ok
}

func (s *ironProxyClashStore) clear(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, projectID)
}

// recordClashProbe updates projectID's clash record from a probe of its
// iron-proxy's listen addresses that returned clash and err. A probe
// that completed sets the record to what it found: the clash, or none,
// so a stale clash never outlives an attempt that found every port
// free. A probe that failed proved nothing and leaves the record as it
// was. It returns the record of a clash this probe found, else nil.
func recordClashProbe(projectID string, clash *wire.IronProxyPortClash, err error) *wire.IronProxyPortClash {
	if err != nil {
		return nil
	}
	if clash == nil {
		ironProxyClashes.clear(projectID)
		return nil
	}
	c := ironProxyClashes.record(projectID, *clash)
	return &c
}

// markIronProxyDown writes projectID's iron-proxy as missing to cache
// (nil in tests that do not read it), with the clash record and the
// needs-secrets and rebind notes (proxyHealthNotes; proxy may be nil)
// that ComputeProxyHealth reads, so the row matches the next computed
// one.
func markIronProxyDown(projectID string, cfg identity.Config, proxy *ProxyServer, cache *StateCache) {
	if cache == nil {
		return
	}
	h := wire.ProxyHealth{Status: wire.ProxyMissing}
	_, h.NeedsSecrets, h.Rebind = proxyHealthNotes(cfg, proxy, projectID)
	if clash, ok := ironProxyClashes.get(projectID); ok {
		h.PortClash = &clash
	}
	cache.SetIronProxyHealth(projectID, h)
}

// ironProxyDown is how a start, apply or heal fails once the iron-proxy
// it started for projectID with c has ended: it exited at once, or it
// was stopped after failing its readiness check. It probes c's
// addresses (recordClashProbe), records the iron-proxy missing
// (markIronProxyDown), and returns an error naming the held address
// when there is a clash, else cause. With no clash it is a failed
// attempt, as a failed heal is: the iron-proxy stays missing, the
// watchdog does not try again, and `devm reconcile` or `devm start`
// heals it — the "Giving up" section of
// docs/superpowers/specs/2026-11-23-daemon-heals-iron-proxy-design.md.
func ironProxyDown(projectID string, c IronProxyConfig, cfg identity.Config, proxy *ProxyServer, cache *StateCache, cause error) error {
	clash, err := findIronProxyPortClash(projectID, c)
	stored := recordClashProbe(projectID, clash, err)
	markIronProxyDown(projectID, cfg, proxy, cache)
	if err != nil {
		return fmt.Errorf("%w; probing its listen addresses: %v", cause, err)
	}
	if stored != nil {
		return &ironProxyPortClashError{Clash: *stored}
	}
	return cause
}

// ironProxySpawnFailed is how a start, apply or heal fails when spawning
// projectID's iron-proxy with c returned err. Each caller stopped the
// project's iron-proxy before the spawn, so none runs now. Only a
// process that started and exited at once can have hit a held port:
// that case fails through ironProxyDown, and a clash error carries err
// as its cause. Any other failure, before a process started, is err
// unchanged, with no probe, so the clash record stays as it was; as any
// failed attempt, the iron-proxy reads missing at once (see
// ironProxyDown).
func ironProxySpawnFailed(projectID string, c IronProxyConfig, cfg identity.Config, proxy *ProxyServer, cache *StateCache, err error) error {
	if !errors.Is(err, supervisor.ErrExitedAtOnce) {
		markIronProxyDown(projectID, cfg, proxy, cache)
		return fmt.Errorf("spawn iron-proxy: %w", err)
	}
	down := ironProxyDown(projectID, c, cfg, proxy, cache, fmt.Errorf("spawn iron-proxy: %w", err))
	var clash *ironProxyPortClashError
	if errors.As(down, &clash) {
		clash.Cause = err
	}
	return down
}

// ironProxyExitHandler is the supervisor exit handler of projectID's
// iron-proxy spawned with c. It records the project's iron-proxy as
// missing in cache (nil in tests that do not read it) the moment it
// exits, and decides whether the supervisor runs it again: not when
// another process now holds one of its listen addresses, which a run on
// the same ports cannot bind.
func ironProxyExitHandler(projectID string, c IronProxyConfig, cfg identity.Config, proxy *ProxyServer, cache *StateCache) func() bool {
	return func() bool {
		clash, err := findIronProxyPortClash(projectID, c)
		if err != nil {
			daemonlog.Errorf(daemonlog.WithProject(context.Background(), projectID), "iron-proxy: %s: probe its listen addresses after it exited: %v; running it again", projectID, err)
		}
		recordClashProbe(projectID, clash, err)
		markIronProxyDown(projectID, cfg, proxy, cache)
		return clash == nil
	}
}

// proveIronProxyReady runs the readiness check on projectID's iron-proxy
// just spawned with c. Ready, it clears the project's recorded clash.
// Not ready, it stops the iron-proxy, so no failed request leaves one
// crash-looping behind it, and fails through ironProxyDown.
func proveIronProxyReady(ctx context.Context, sup *supervisor.Supervisor, projectID string, c IronProxyConfig, cfg identity.Config, proxy *ProxyServer, cache *StateCache) error {
	key := supervisor.Key{ProjectID: projectID, Role: supervisor.RoleProxy}
	err := waitIronProxyReady(c, func() bool { return sup.Status(key).Running })
	if err == nil {
		ironProxyClashes.clear(projectID)
		return nil
	}
	if serr := stopIfPresent(ctx, sup, key); serr != nil {
		return fmt.Errorf("%w; stopping it: %v", err, serr)
	}
	return ironProxyDown(projectID, c, cfg, proxy, cache, err)
}
