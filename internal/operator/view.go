package operator

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/route"
)

// watchReconnectDelay is how long the operator waits before reopening a
// Watch stream that ended.
const watchReconnectDelay = time.Second

// operatorView is the operator's copy of what the host holds of each
// project, kept from the host's Watch stream: the records, and the
// routes in them as a route table of its own.
type operatorView struct {
	rts *route.Routes

	mu        sync.Mutex
	records   map[string]*hostv1.ProjectRecord
	listeners []func(rec *hostv1.ProjectRecord, gone bool)
	// rev is the host's watch revision the view holds every project's
	// state as of: the latest revision taken outside a full state, or
	// the revision the full state's synced named. A full state's
	// records come in no order, so they move it only at synced.
	rev       uint64
	advancers []func(rev uint64)
	syncers   []func()
	poppers   []func(req *hostv1.PopRequest)

	synced     chan struct{}
	syncedOnce sync.Once
}

func newOperatorView(tld string) *operatorView {
	return &operatorView{
		rts:     route.New(tld),
		records: map[string]*hostv1.ProjectRecord{},
		synced:  make(chan struct{}),
	}
}

// run keeps the view from host's Watch until ctx ends, reopening the
// stream watchReconnectDelay after it ends.
func (v *operatorView) run(ctx context.Context, host hostv1.HostServiceClient) {
	for {
		err := v.watch(ctx, host)
		if ctx.Err() != nil {
			return
		}
		daemonlog.Errorf(ctx, "watch: the host's stream ended: %v; reopening in %s", err, watchReconnectDelay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchReconnectDelay):
		}
	}
}

// watch reads one Watch stream until it ends. The full state it opens
// with replaces the view: a project it does not name is dropped.
func (v *operatorView) watch(ctx context.Context, host hostv1.HostServiceClient) error {
	stream, err := host.Watch(ctx, &hostv1.WatchRequest{})
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for {
		ev, err := stream.Recv()
		if err != nil {
			return err
		}
		switch e := ev.GetEvent().(type) {
		case *hostv1.WatchEvent_Project:
			if named != nil {
				named[e.Project.GetProject()] = true
				v.take(e.Project, false)
				continue
			}
			v.put(e.Project)
		case *hostv1.WatchEvent_ProjectGone:
			v.drop(e.ProjectGone.GetProject(), e.ProjectGone.GetRevision())
		case *hostv1.WatchEvent_Synced:
			if named == nil {
				return fmt.Errorf("the host sent synced twice")
			}
			v.resynced(e.Synced.GetRevision(), named)
			named = nil
			daemonlog.Infof(ctx, "watch: synced with the host at revision %d", e.Synced.GetRevision())
			v.syncedOnce.Do(func() { close(v.synced) })
		case *hostv1.WatchEvent_Pop:
			v.mu.Lock()
			poppers := v.poppers
			v.mu.Unlock()
			for _, fn := range poppers {
				fn(e.Pop)
			}
		default:
			return fmt.Errorf("the host sent an event the operator does not handle: %v", ev)
		}
	}
}

// put takes a record published after the full state.
func (v *operatorView) put(rec *hostv1.ProjectRecord) { v.take(rec, true) }

// take stores rec, moving the view's revision to rec's when advance.
func (v *operatorView) take(rec *hostv1.ProjectRecord, advance bool) {
	v.mu.Lock()
	v.records[rec.GetProject()] = rec
	if set := rec.GetRouteSet(); set != nil {
		v.rts.ReplaceProject(rec.GetProject(), routesFromProto(set))
	} else {
		v.rts.Remove(rec.GetProject())
	}
	if advance {
		v.rev = max(v.rev, rec.GetRevision())
	}
	rev, listeners, advancers := v.rev, v.listeners, v.advancers
	v.mu.Unlock()
	for _, fn := range listeners {
		fn(rec, false)
	}
	if advance {
		for _, fn := range advancers {
			fn(rev)
		}
	}
}

// drop forgets project, gone from the host at revision rev.
func (v *operatorView) drop(project string, rev uint64) {
	v.forget(project)
	v.advance(rev)
}

// resynced ends a full state that named the projects in named, as of
// revision rev: every other project is forgotten.
func (v *operatorView) resynced(rev uint64, named map[string]bool) {
	for _, project := range v.projects() {
		if !named[project] {
			v.forget(project)
		}
	}
	v.advance(rev)
	v.mu.Lock()
	syncers := v.syncers
	v.mu.Unlock()
	for _, fn := range syncers {
		fn()
	}
}

func (v *operatorView) forget(project string) {
	v.mu.Lock()
	rec, ok := v.records[project]
	delete(v.records, project)
	v.rts.Remove(project)
	listeners := v.listeners
	v.mu.Unlock()
	if !ok {
		return
	}
	for _, fn := range listeners {
		fn(rec, true)
	}
}

func (v *operatorView) advance(rev uint64) {
	v.mu.Lock()
	v.rev = max(v.rev, rev)
	rev, advancers := v.rev, v.advancers
	v.mu.Unlock()
	for _, fn := range advancers {
		fn(rev)
	}
}

func routesFromProto(set *hostv1.RouteSet) []route.Route {
	rs := make([]route.Route, 0, len(set.GetRoutes()))
	for _, rt := range set.GetRoutes() {
		rs = append(rs, route.Route{
			Hostname:    rt.GetHostname(),
			BackendHost: rt.GetBackendHost(),
			BackendPort: int(rt.GetBackendPort()),
			Direct:      rt.GetDirect(),
			Project:     rt.GetProject(),
			ExposeHost:  rt.GetExposeHost(),
		})
	}
	return rs
}

func (v *operatorView) projects() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, 0, len(v.records))
	for project := range v.records {
		out = append(out, project)
	}
	return out
}

// running are the projects whose VM the host reports running.
func (v *operatorView) running() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []string
	for project, rec := range v.records {
		if rec.GetVmRunning() {
			out = append(out, project)
		}
	}
	return out
}

// waitSynced returns once the view holds the host's full state for the
// first time, or ctx's error.
func (v *operatorView) waitSynced(ctx context.Context) error {
	select {
	case <-v.synced:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// record is the host's latest record of project.
func (v *operatorView) record(project string) (*hostv1.ProjectRecord, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	rec, ok := v.records[project]
	return rec, ok
}

// routes is the view's copy of the host's route table.
func (v *operatorView) routes() *route.Routes { return v.rts }

// onRecord registers fn, called from the watch loop with each record
// the view takes, and with a project's last record when it is gone.
func (v *operatorView) onRecord(fn func(rec *hostv1.ProjectRecord, gone bool)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.listeners = append(v.listeners, fn)
}

// onAdvance registers fn, called from the watch loop with the view's
// revision each time an event moves it.
func (v *operatorView) onAdvance(fn func(rev uint64)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.advancers = append(v.advancers, fn)
}

// onSynced registers fn, called from the watch loop once each full
// state the host sends is in the view.
func (v *operatorView) onSynced(fn func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.syncers = append(v.syncers, fn)
}

// onPop registers fn, called from the watch loop with each pop request
// the host sends.
func (v *operatorView) onPop(fn func(req *hostv1.PopRequest)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.poppers = append(v.poppers, fn)
}

// state is the host's latest record of project, if it holds one, and
// the revision the view holds every project's state as of.
func (v *operatorView) state(project string) (rec *hostv1.ProjectRecord, ok bool, rev uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	rec, ok = v.records[project]
	return rec, ok, v.rev
}

// addressKeeper holds the operator's address book, and each project's
// browser listeners, against its view of the host. Its rule:
//   - A project the host reports running with its address bound has
//     its browser listeners kept bound on the address the book holds.
//   - Any other project has them closed.
//   - A project keeps its address while the host reports it bound;
//     otherwise, once its listeners are closed, the address is
//     released.
//
// That one rule releases after a stop, a destroy, a failed or
// cancelled start, and a start the previous daemon died in, and binds
// after a daemon restart and an adopt in place.
//
// The rule waits while a start or reconcile of the project is in
// flight: those bind and move the listeners themselves. An operation
// ends with the host's revision once its writes are published (its
// settle revision). Until the view holds the host's state as of that
// revision, the view may not show what the operation left, so nothing
// is decided for the project; the event that brings the view there
// decides.
type addressKeeper struct {
	book      *addressBook
	view      *operatorView
	listeners listenerHooks

	// mu guards inFlight and settle, and makes each decision whole: an
	// operation that begins after the decision allocates afresh, and no
	// address is released while its listeners are still open.
	mu       sync.Mutex
	inFlight map[string]int
	settle   map[string]uint64
	// ended, when set, is called with the project once each end has
	// applied the rule; tests wait on it.
	ended func(project string)
}

// listenerHooks are what the keeper's rule does with a project's
// browser listeners.
type listenerHooks struct {
	// bind has project's listeners bound on ip, in the background, and
	// returns the bind it started: closed once it is over, nil when it
	// started none.
	bind func(project, ip string) <-chan struct{}
	// close closes them; once it returns nothing listens for project.
	close func(project string)
}

// newAddressKeeper returns a keeper of book that applies its rule to
// every record view takes, every project it drops, every project whose
// settle revision the view reaches, and every project once each full
// state is in the view.
func newAddressKeeper(book *addressBook, view *operatorView, listeners listenerHooks) *addressKeeper {
	k := &addressKeeper{book: book, view: view, listeners: listeners, inFlight: map[string]int{}, settle: map[string]uint64{}}
	view.onRecord(func(rec *hostv1.ProjectRecord, _ bool) { k.apply(rec.GetProject()) })
	view.onAdvance(k.settled)
	view.onSynced(k.applyAll)
	return k
}

// begin marks an operation on project in flight and returns the
// project's address, allocating one when it has none. end marks the
// operation over; the caller calls it once the host has answered the
// operation, with the answer's settle revision, and the rule then
// applies. nil means the operator stopped reading before the host
// answered (the daemon is stopping, or the stream broke): what the host
// is doing is unknown, so nothing is decided and the address is kept.
// The next boot's first sync frees it if the host does not report it
// bound. A project name the host would refuse is a
// *operatorBadRequest, and the book never sees it.
func (k *addressKeeper) begin(project string) (ip string, end func(settled *uint64), err error) {
	if err := projectname.ValidSessionProject(project); err != nil {
		return "", nil, &operatorBadRequest{Err: err}
	}
	k.mu.Lock()
	k.inFlight[project]++
	k.mu.Unlock()
	end = func(settled *uint64) {
		k.mu.Lock()
		k.inFlight[project]--
		if k.inFlight[project] == 0 {
			delete(k.inFlight, project)
		}
		if settled != nil && *settled > k.settle[project] {
			k.settle[project] = *settled
		}
		ended := k.ended
		k.mu.Unlock()
		if settled != nil {
			k.apply(project)
		}
		if ended != nil {
			ended(project)
		}
	}
	ip, err = k.book.allocate(project)
	if err != nil {
		// The allocation failed, so the book holds nothing to release.
		end(nil)
		return "", nil, err
	}
	return ip, end, nil
}

// settled applies the rule to every project whose settle revision the
// view has reached at rev.
func (k *addressKeeper) settled(rev uint64) {
	k.mu.Lock()
	var due []string
	for project, s := range k.settle {
		if s <= rev {
			due = append(due, project)
		}
	}
	k.mu.Unlock()
	for _, project := range due {
		k.apply(project)
	}
}

// apply applies the rule to project, unless an operation on it is in
// flight or the view has not reached its settle revision. It reports
// whether the rule has project's listeners bound, and returns the bind
// it started (nil when it started none).
func (k *addressKeeper) apply(project string) (done <-chan struct{}, wantBound bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.inFlight[project] > 0 {
		return nil, false
	}
	rec, ok, rev := k.view.state(project)
	if s, pending := k.settle[project]; pending {
		if rev < s {
			return nil, false
		}
		delete(k.settle, project)
	}
	if ok && rec.GetVmRunning() && rec.GetAddressBound() {
		if ip, held := k.book.lookup(project); held {
			return k.listeners.bind(project, ip), true
		}
	}
	// close runs under mu: the release below must follow it in the same
	// decision. With mu let go between them, a start beginning meanwhile
	// would have its address released under it, and a bind decided
	// meanwhile could be undone by this close.
	k.listeners.close(project)
	if ok && rec.GetAddressBound() {
		return nil, false
	}
	if err := k.book.release(project); err != nil {
		daemonlog.Errorf(daemonlog.WithProject(context.Background(), project), "addresses: release the address of %s: %v", project, err)
	}
	return nil, false
}

// applyAll applies the rule to every project the view or the book
// holds. It runs once each full state is in the view: a project the
// host does not report at all has no record to apply it to.
func (k *addressKeeper) applyAll() {
	projects := k.book.all()
	for _, project := range k.view.projects() {
		projects[project] = ""
	}
	for project := range projects {
		k.apply(project)
	}
}
