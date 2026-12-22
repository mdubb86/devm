package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/helper"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
)

// addressesFile is the address book's file under the runtime dir: a
// JSON object mapping project to its pool address.
const addressesFile = "addresses.json"

// AddressBookPath is where cfg's address book lives.
func AddressBookPath(cfg identity.Config) string {
	return filepath.Join(cfg.RuntimeDir(), addressesFile)
}

// addressBook is the operator's record of which pool address each
// project holds. It persists every change before reporting it, so an
// address handed out is never handed out again after a restart.
type addressBook struct {
	cfg  identity.Config
	path string

	// mu guards addrs and the file together: a decision made on addrs
	// is on disk before another caller can read addrs.
	mu    sync.Mutex
	addrs map[string]string
}

// loadAddressBook reads cfg's address book. A missing file is an empty
// book; any file the book would not have written is an error, since
// guessing at it could hand one address to two projects.
func loadAddressBook(cfg identity.Config) (*addressBook, error) {
	path := AddressBookPath(cfg)
	book := &addressBook{cfg: cfg, path: path, addrs: map[string]string{}}
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return book, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read address book %s: %w", path, err)
	}
	var addrs map[string]string
	if err := json.Unmarshal(body, &addrs); err != nil {
		return nil, fmt.Errorf("parse address book %s: %w", path, err)
	}
	if addrs == nil {
		return nil, fmt.Errorf("parse address book %s: not a JSON object", path)
	}
	pool := cfg.PoolIPs()
	owner := make(map[string]string, len(addrs))
	for _, project := range slices.Sorted(maps.Keys(addrs)) {
		if err := projectname.ValidProjectName(project); err != nil {
			return nil, fmt.Errorf("address book %s: %w", path, err)
		}
		ip := addrs[project]
		if !slices.Contains(pool, ip) {
			return nil, fmt.Errorf("address book %s: project %s holds %q, outside the pool %s..%s", path, project, ip, pool[0], pool[len(pool)-1])
		}
		if other, dup := owner[ip]; dup {
			return nil, fmt.Errorf("address book %s: projects %s and %s both hold %s", path, other, project, ip)
		}
		owner[ip] = project
	}
	book.addrs = addrs
	return book, nil
}

// allocate returns project's address, picking the lowest free pool
// address when it has none. Fails when the pool is exhausted, and for a
// project name the book could not load back.
func (b *addressBook) allocate(project string) (string, error) {
	if err := projectname.ValidProjectName(project); err != nil {
		return "", fmt.Errorf("address book: %w", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ip, ok := b.addrs[project]; ok {
		return ip, nil
	}
	return b.pickLocked(project, b.addrs)
}

// move gives project, which holds from, the lowest free pool address
// other than from, swapping it in for from with one persist. A failure
// leaves from in place.
func (b *addressBook) move(project, from string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ip, ok := b.addrs[project]; !ok || ip != from {
		return "", fmt.Errorf("address book: %s does not hold %s", project, from)
	}
	rest := maps.Clone(b.addrs)
	delete(rest, project)
	return b.pickLocked(project, rest)
}

// moveBack undoes a move of project from from to to: project holds
// from again, with one persist. It fails, changing nothing, when
// project no longer holds to or another project has taken from since.
func (b *addressBook) moveBack(project, from, to string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ip, ok := b.addrs[project]; !ok || ip != to {
		return fmt.Errorf("address book: %s does not hold %s", project, to)
	}
	for id, ip := range b.addrs {
		if ip == from {
			return fmt.Errorf("address book: %s holds %s", id, from)
		}
	}
	next := maps.Clone(b.addrs)
	next[project] = from
	if err := b.persist(next); err != nil {
		return err
	}
	b.addrs = next
	daemonlog.Infof(daemonlog.WithProject(context.Background(), project), "addresses: %s moved back to %s from %s", project, from, to)
	return nil
}

// pickLocked gives project the lowest pool address no project in the
// book holds and no foreign socket squats, and persists rest with it as
// the book. Caller holds b.mu.
func (b *addressBook) pickLocked(project string, rest map[string]string) (string, error) {
	heldBy := make(map[string]string, len(b.addrs))
	for id, ip := range b.addrs {
		heldBy[ip] = id
	}
	var listenerHeld []string
	for _, ip := range b.cfg.PoolIPs() {
		if _, held := heldBy[ip]; held {
			continue
		}
		// The project's own softnet binds nothing until the expose map
		// is pushed (after allocation), so any holder of :22 here is
		// foreign — skip the address rather than cross-wire it.
		inUse, err := probeIPInUse(b.cfg, ip)
		if err != nil {
			return "", fmt.Errorf("check whether pool IP %s:22 is in use: %w", ip, err)
		}
		if inUse {
			daemonlog.Errorf(daemonlog.WithProject(context.Background(), project), "addresses: pool IP %s:22 is held by a socket outside daemon state (orphan softnet, or sshd ListenAddress %s) — skipping it for %s", ip, ip, project)
			listenerHeld = append(listenerHeld, ip)
			continue
		}
		next := maps.Clone(rest)
		next[project] = ip
		if err := b.persist(next); err != nil {
			return "", err
		}
		b.addrs = next
		daemonlog.Infof(daemonlog.WithProject(context.Background(), project), "addresses: %s holds %s", project, ip)
		return ip, nil
	}
	return "", poolExhaustedError(b.cfg, heldBy, listenerHeld)
}

// poolExhaustedError formats the exhaustion error with each slot's
// reason — which project claims it, or that a socket outside daemon
// state holds its :22 — so the operator can identify what to
// free without hunting for phantom projects. heldBy is ip→project for
// every address already handed out; listenerHeld is the slots
// probeIPInUse found held.
func poolExhaustedError(cfg identity.Config, heldBy map[string]string, listenerHeld []string) error {
	size := cfg.PoolEnd - cfg.PoolStart + 1
	byProject := make([]string, 0, len(heldBy))
	for ip, id := range heldBy {
		byProject = append(byProject, fmt.Sprintf("%s=%s", ip, id))
	}
	sort.Slice(byProject, func(i, j int) bool { return lastOctet(byProject[i]) < lastOctet(byProject[j]) })
	sort.Slice(listenerHeld, func(i, j int) bool { return lastOctet(listenerHeld[i]) < lastOctet(listenerHeld[j]) })
	var b strings.Builder
	fmt.Fprintf(&b, "project IP pool exhausted (%d slots)", size)
	if len(byProject) > 0 {
		fmt.Fprintf(&b, "; held by projects: %s", strings.Join(byProject, ", "))
	}
	if len(listenerHeld) > 0 {
		fmt.Fprintf(&b, "; :22 held by a socket outside daemon state: %s (orphan softnet, or an sshd ListenAddress bound to these IPs — a wildcard *:22 from macOS Remote Login does NOT trigger this)", strings.Join(listenerHeld, ", "))
	}
	b.WriteString("; free a slot with `devm stop <project>` or remove the blocking listener")
	return fmt.Errorf("%s", b.String())
}

// lastOctet parses the trailing N from "127.42.0.N" or "127.42.0.N=…"
// so pool IPs sort numerically rather than lexicographically. Returns
// a large sentinel on parse failure so malformed entries sort last
// without altering the error's intent.
func lastOctet(s string) int {
	if i := strings.Index(s, "="); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "."); i >= 0 {
		if n, err := strconv.Atoi(s[i+1:]); err == nil {
			return n
		}
	}
	return 1 << 30
}

// release frees project's address. Idempotent.
func (b *addressBook) release(project string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ip, ok := b.addrs[project]
	if !ok {
		return nil
	}
	next := maps.Clone(b.addrs)
	delete(next, project)
	if err := b.persist(next); err != nil {
		return err
	}
	b.addrs = next
	daemonlog.Infof(daemonlog.WithProject(context.Background(), project), "addresses: %s released %s", project, ip)
	return nil
}

// lookup returns project's address, if it holds one.
func (b *addressBook) lookup(project string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ip, ok := b.addrs[project]
	return ip, ok
}

// all returns a copy of every project's address.
func (b *addressBook) all() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.addrs)
}

// persist writes addrs to the book's file through a synced temp file
// and a rename, then syncs the directory, so a crash leaves either the
// old book or the new one, and the new one once persist returns. Caller
// holds b.mu.
func (b *addressBook) persist(addrs map[string]string) error {
	body, err := json.Marshal(addrs)
	if err != nil {
		return fmt.Errorf("encode address book: %w", err)
	}
	dir := filepath.Dir(b.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	tmp, err := os.CreateTemp(dir, addressesFile+".*")
	if err != nil {
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	if err := os.Rename(tmpPath, b.path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("write address book %s: %w", b.path, err)
	}
	return nil
}

// syncDir flushes dir's entries, a rename into it among them, to disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// probeIPInUse reports whether another socket holds ip:22. Every
// project's softnet binds :22 on its ProjectIP, so a holder on an IP
// the daemon considers free is a process outside daemon state —
// typically an orphaned VM whose state snapshot was lost (daemon state
// and running VMs have independent lifetimes: VMs survive daemon
// uninstall/reinstall and state-dir loss). Handing out such an address
// cross-wires DNS and ingress: the name resolves to the new project
// while :22 keeps answering with the orphan's sshd.
//
// It asks the root helper for the same bind the softnet would make;
// the helper answers whether the address is in use. A wildcard *:22
// (macOS Remote Login) does not stop that bind, so it does not count.
// Any other failure is returned, never read as a free address.
//
// Var so unit tests can stub machine state; the package's TestMain
// makes an unstubbed call fail.
var probeIPInUse = probeIPInUseWithHelper

func probeIPInUseWithHelper(cfg identity.Config, ip string) (bool, error) {
	return helper.NewClient(cfg).TCPInUse(ip, 22)
}
