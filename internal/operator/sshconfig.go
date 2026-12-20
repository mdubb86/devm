package operator

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
)

// operatorSSHConfig keeps devm's ssh_config: one entry for each project
// the operator's view reports running, and for each project attached
// to that the view does not show yet.
type operatorSSHConfig struct {
	ident identity.Config
	view  *operatorView

	// mu makes each write whole, the read of the view it writes from
	// included, so an older read never overwrites a newer one. It
	// guards pending and written.
	mu sync.Mutex
	// pending holds each project attached to before the view reached
	// the attach's settled revision, with that revision: until the view
	// gets there, it may not show the project running.
	pending map[string]uint64
	// written is the set of projects the file was last written with.
	written map[string]bool
}

// newOperatorSSHConfig returns the ssh_config of ident, written as the
// set of projects in it changes and at each full state view takes.
func newOperatorSSHConfig(ident identity.Config, view *operatorView) *operatorSSHConfig {
	c := &operatorSSHConfig{ident: ident, view: view, pending: map[string]uint64{}}
	view.onRecord(func(*hostv1.ProjectRecord, bool) { c.follow(false) })
	view.onAdvance(c.settled)
	view.onSynced(func() { c.follow(true) })
	return c
}

// follow writes the file when the set of projects in it changed, or
// always. A failure is logged; the next change or full state writes
// again.
func (c *operatorSSHConfig) follow(always bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	set := c.projects()
	if !always && maps.Equal(set, c.written) {
		return
	}
	if err := c.write(set); err != nil {
		daemonlog.Errorf(context.Background(), "ssh_config: write the entries of %v: %v", slices.Sorted(maps.Keys(set)), err)
	}
}

// settled drops from pending every project whose settled revision the
// view has reached at rev, and writes the file when that changed it.
func (c *operatorSSHConfig) settled(rev uint64) {
	c.mu.Lock()
	dropped := false
	for project, s := range c.pending {
		if s <= rev {
			delete(c.pending, project)
			dropped = true
		}
	}
	c.mu.Unlock()
	if dropped {
		c.follow(false)
	}
}

// attach writes the file with project in it. The host answered, at
// revision settled, that project runs; until the view reaches settled,
// project stays in the file whatever the view shows.
func (c *operatorSSHConfig) attach(project string, settled uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, _, rev := c.view.state(project); rev < settled {
		c.pending[project] = max(c.pending[project], settled)
	}
	set := c.projects()
	set[project] = true
	return c.write(set)
}

// projects are the view's running projects and the pending ones. The
// caller holds c.mu.
func (c *operatorSSHConfig) projects() map[string]bool {
	set := map[string]bool{}
	for _, p := range c.view.running() {
		set[p] = true
	}
	for p := range c.pending {
		set[p] = true
	}
	return set
}

// write replaces the file with one entry per project in set. The caller
// holds c.mu.
func (c *operatorSSHConfig) write(set map[string]bool) error {
	entries := make([]sshconfig.Entry, 0, len(set))
	for p := range set {
		entries = append(entries, sshconfig.Entry{Name: p})
	}
	if err := sshconfig.Emit(c.ident, entries); err != nil {
		return err
	}
	// Emit writes nothing when the runtime dir is gone (devm is
	// uninstalled); there is nothing to retry, and the next daemon
	// rewrites the file at its first full state.
	c.written = set
	return nil
}
