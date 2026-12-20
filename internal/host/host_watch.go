package host

import (
	"context"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/route"
)

// watchSubscriberBuffer is how many events a watcher may fall behind
// before the hub drops it.
const watchSubscriberBuffer = 256

// watchHub hands each change to a project's record to every watcher.
// It never waits on one: a watcher whose buffer is full is dropped.
// Every record event it publishes, for any project, takes the next
// revision; a pop request takes none.
// The stores call changed in the writing goroutine, so once a write
// returns, revision reports at least the revision that published it.
type watchHub struct {
	build func(project string) (*hostv1.ProjectRecord, bool)
	// cache and routes are the stores watchStores hooked the hub into.
	// Adopt writes them only through the hub, so the hub is told of
	// every write it makes.
	cache  *StateCache
	routes *route.Routes

	mu   sync.Mutex
	rev  uint64
	last map[string]*hostv1.ProjectRecord
	subs map[*watchSubscriber]struct{}
}

// revision is the revision of the latest event the hub published.
func (h *watchHub) revision() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rev
}

// settledStatus is a failed start's or reconcile's status err with the
// hub's revision attached as a SettledRevision detail. The caller has
// made every write the call will make.
func (h *watchHub) settledStatus(err error) error {
	return hostapi.WithSettledRevision(status.Convert(err), h.revision()).Err()
}

type watchSubscriber struct {
	events chan *hostv1.WatchEvent
	// dropped is closed when the hub drops the subscriber for falling
	// behind.
	dropped chan struct{}
}

// newWatchHub returns a hub whose records build makes; build reports
// false for a project the host no longer holds.
func newWatchHub(build func(project string) (*hostv1.ProjectRecord, bool)) *watchHub {
	return &watchHub{
		build: build,
		last:  map[string]*hostv1.ProjectRecord{},
		subs:  map[*watchSubscriber]struct{}{},
	}
}

// watchStores returns a hub of the records of cache, routes and addrs,
// told of every write to them, holding a record of each project cache
// and routes hold now. addrs is not read for projects: it is
// ironProxyState, which is process-wide, so a test host would take in
// entries other tests left; the daemon builds the hub before anything
// writes an address.
func watchStores(cache *StateCache, routes *route.Routes, addrs *projectInfoStore) *watchHub {
	hub := newWatchHub(func(project string) (*hostv1.ProjectRecord, bool) {
		return projectRecord(cache, routes, addrs, project)
	})
	hub.cache, hub.routes = cache, routes
	cache.onChange = hub.changed
	routes.SetOnChange(hub.changed)
	addrs.setOnChange(hub.changed)
	for project := range cache.AllProjectRows() {
		hub.changed(project)
	}
	for project := range routes.AllByProject() {
		hub.changed(project)
	}
	return hub
}

// projectRecord is what the stores hold of project, or false when they
// hold nothing.
func projectRecord(cache *StateCache, routes *route.Routes, addrs *projectInfoStore, project string) (*hostv1.ProjectRecord, bool) {
	row, hasRow := cache.ProjectRow(project)
	rs, hasRoutes := routes.ProjectRoutes(project)
	info, hasAddr := addrs.get(project)
	if !hasRow && !hasRoutes && !hasAddr {
		return nil, false
	}
	rec := &hostv1.ProjectRecord{
		Project:      project,
		VmRunning:    hasRow && row.VMState == VMRunning,
		AddressBound: hasAddr && info.ProjectIP != "",
	}
	if hasRoutes {
		rec.RouteSet = &hostv1.RouteSet{}
		for _, rt := range rs {
			rec.RouteSet.Routes = append(rec.RouteSet.Routes, routeProto(rt))
		}
	}
	if hasRow {
		rec.IronProxyHealth = proxyHealthProto(row.IronProxyHealth)
	}
	return rec, true
}

func routeProto(rt route.Route) *hostv1.Route {
	out := &hostv1.Route{
		Hostname:    rt.Hostname,
		BackendPort: int32(rt.BackendPort),
		Direct:      rt.Direct,
		Project:     rt.Project,
		ExposeHost:  rt.ExposeHost,
	}
	if rt.BackendHost != "" {
		out.BackendHost = proto.String(rt.BackendHost)
	}
	return out
}

// changed rebuilds project's record and sends it to every watcher when
// it differs from the last one sent, or project_gone when the project
// has no record left. Building under the hub's lock makes the last call
// send the latest state.
func (h *watchHub) changed(project string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, ok := h.build(project)
	prev, had := h.last[project]
	if !ok {
		if !had {
			return
		}
		delete(h.last, project)
		h.rev++
		h.broadcastLocked(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_ProjectGone{ProjectGone: &hostv1.ProjectGone{Project: project, Revision: h.rev}}})
		return
	}
	if had {
		rec.Revision = prev.GetRevision()
		if proto.Equal(prev, rec) {
			return
		}
	}
	h.rev++
	rec.Revision = h.rev
	h.last[project] = rec
	h.broadcastLocked(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_Project{Project: rec}})
}

// send hands ev, which no store holds, to every watcher and reports how
// many it reached.
func (h *watchHub) send(ev *hostv1.WatchEvent) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.broadcastLocked(ev)
}

// broadcastLocked hands ev to every watcher and reports how many it
// reached: a watcher whose buffer is full is dropped instead.
func (h *watchHub) broadcastLocked(ev *hostv1.WatchEvent) int {
	reached := 0
	for sub := range h.subs {
		select {
		case sub.events <- ev:
			reached++
		default:
			delete(h.subs, sub)
			close(sub.dropped)
		}
	}
	return reached
}

// subscribe returns every record the hub holds now, then synced at the
// hub's revision, and a subscriber that gets each change after them.
func (h *watchHub) subscribe() ([]*hostv1.WatchEvent, *watchSubscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	full := make([]*hostv1.WatchEvent, 0, len(h.last)+1)
	for _, rec := range h.last {
		full = append(full, &hostv1.WatchEvent{Event: &hostv1.WatchEvent_Project{Project: rec}})
	}
	full = append(full, &hostv1.WatchEvent{Event: &hostv1.WatchEvent_Synced{Synced: &hostv1.Synced{Revision: h.rev}}})
	sub := &watchSubscriber{events: make(chan *hostv1.WatchEvent, watchSubscriberBuffer), dropped: make(chan struct{})}
	h.subs[sub] = struct{}{}
	return full, sub
}

func (h *watchHub) unsubscribe(sub *watchSubscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, sub)
}

// Watch sends the host's full state, then synced, then each change,
// until the watcher goes away or falls behind.
func (s *hostService) Watch(_ *hostv1.WatchRequest, stream hostv1.HostService_WatchServer) error {
	full, sub := s.watch.subscribe()
	defer s.watch.unsubscribe(sub)
	daemonlog.Infof(stream.Context(), "watch: a watcher opened (%d projects)", len(full)-1)
	for _, ev := range full {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	for {
		select {
		case <-sub.dropped:
			return watcherDropped()
		default:
		}
		select {
		case <-sub.dropped:
			return watcherDropped()
		case ev := <-sub.events:
			if err := stream.Send(ev); err != nil {
				return err
			}
		case <-stream.Context().Done():
			daemonlog.Infof(stream.Context(), "watch: a watcher went away")
			return status.FromContextError(stream.Context().Err()).Err()
		}
	}
}

func watcherDropped() error {
	daemonlog.Errorf(context.Background(), "watch: a watcher fell %d events behind; dropped it", watchSubscriberBuffer)
	return status.Errorf(codes.ResourceExhausted, "the watcher fell %d events behind", watchSubscriberBuffer)
}
