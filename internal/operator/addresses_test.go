package operator

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/wire"
)

// newTestAddressBook loads an address book from an empty runtime dir
// under a temporary HOME, with the pool-IP check stubbed to "free" so
// the test never asks the root helper about live machine state.
func newTestAddressBook(t *testing.T) *addressBook {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	stubPoolFree(t)
	return testAddressBookHere(t)
}

// stubPoolFree makes every pool address read as free until the test
// ends.
func stubPoolFree(t *testing.T) {
	t.Helper()
	old := probeIPInUse
	probeIPInUse = func(identity.Config, string) (bool, error) { return false, nil }
	t.Cleanup(func() { probeIPInUse = old })
}

// testAddressBookHere loads the address book of the current HOME. The
// pool-IP check is whatever the test has stubbed.
func testAddressBookHere(t *testing.T) *addressBook {
	t.Helper()
	book, err := loadAddressBook(identity.Prod)
	require.NoError(t, err)
	return book
}

func addressesPath() string {
	return AddressBookPath(identity.Prod)
}

func writeAddressesFile(t *testing.T, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(identity.Prod.RuntimeDir(), 0o700))
	require.NoError(t, os.WriteFile(addressesPath(), []byte(body), 0o600))
}

func TestAddressBook_LowestFree_FromEmpty(t *testing.T) {
	book := newTestAddressBook(t)
	ip, err := book.allocate("myapp")
	require.NoError(t, err)
	assert.Equal(t, "127.42.0.1", ip)
}

func TestAddressBook_Idempotent(t *testing.T) {
	book := newTestAddressBook(t)
	first, err := book.allocate("myapp")
	require.NoError(t, err)
	second, err := book.allocate("myapp")
	require.NoError(t, err)
	assert.Equal(t, first, second, "idempotent — same project returns same IP")
}

func TestAddressBook_SkipsAssigned(t *testing.T) {
	book := newTestAddressBook(t)
	_, err := book.allocate("a")
	require.NoError(t, err)
	ipB, err := book.allocate("b")
	require.NoError(t, err)
	assert.Equal(t, "127.42.0.2", ipB)
}

func TestAddressBook_PoolExhaustion(t *testing.T) {
	book := newTestAddressBook(t)
	for i := 1; i <= 20; i++ {
		_, err := book.allocate(itoaSA(i))
		require.NoError(t, err)
	}
	_, err := book.allocate("overflow")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pool exhausted")
}

func TestAddressBook_ReleaseFreesSlot(t *testing.T) {
	book := newTestAddressBook(t)
	_, err := book.allocate("a")
	require.NoError(t, err)
	_, err = book.allocate("b")
	require.NoError(t, err)
	require.NoError(t, book.release("a"))
	ipC, err := book.allocate("c")
	require.NoError(t, err)
	assert.Equal(t, "127.42.0.1", ipC, "c should reuse a's freed slot")
}

func TestAddressBook_ReleaseIdempotent(t *testing.T) {
	book := newTestAddressBook(t)
	require.NoError(t, book.release("nonexistent"))
	_, err := book.allocate("a")
	require.NoError(t, err)
	require.NoError(t, book.release("a"))
	require.NoError(t, book.release("a"))
	_, ok := book.lookup("a")
	assert.False(t, ok)
}

func TestAddressBook_ConcurrentDistinct(t *testing.T) {
	book := newTestAddressBook(t)
	const N = 10
	ips := make(chan string, N)
	errs := make(chan error, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			ip, err := book.allocate(id)
			if err != nil {
				errs <- err
				return
			}
			ips <- ip
		}(fmt.Sprintf("proj-%d", i))
	}
	wg.Wait()
	close(ips)
	close(errs)
	for e := range errs {
		t.Errorf("unexpected alloc error: %v", e)
	}
	seen := map[string]bool{}
	for ip := range ips {
		if seen[ip] {
			t.Errorf("duplicate IP allocated: %s", ip)
		}
		seen[ip] = true
	}
	if len(seen) != N {
		t.Errorf("expected %d distinct IPs, got %d", N, len(seen))
	}
}

// TestAddressBook_SkipsSquattedIP pins the orphaned-VM defense: an IP
// whose :22 another socket holds belongs to a process outside daemon
// state and must be skipped, or DNS for the new project would point at
// the orphan's sshd.
func TestAddressBook_SkipsSquattedIP(t *testing.T) {
	book := newTestAddressBook(t)
	probeIPInUse = func(_ identity.Config, ip string) (bool, error) { return ip == "127.42.0.1" || ip == "127.42.0.2", nil }
	ip, err := book.allocate("a")
	require.NoError(t, err)
	assert.Equal(t, "127.42.0.3", ip, "squatted .1/.2 must be skipped")
}

func TestAddressBook_AllSquattedExhaustsPool(t *testing.T) {
	book := newTestAddressBook(t)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	_, err := book.allocate("a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pool exhausted")
	assert.Contains(t, err.Error(), "127.42.0.1", "error must enumerate the blocked slots")
	assert.Contains(t, err.Error(), ":22 held by a socket outside daemon state", "error must name the cause")
}

// TestAddressBook_ExhaustionErrorNamesMixedCauses pins the shape of the
// exhaustion error: when some slots are held by projects and others by
// foreign listeners, the error names both causes with the specific IPs.
func TestAddressBook_ExhaustionErrorNamesMixedCauses(t *testing.T) {
	book := newTestAddressBook(t)
	_, err := book.allocate("famfolio")
	require.NoError(t, err)
	_, err = book.allocate("everstone")
	require.NoError(t, err)
	_, err = book.allocate("ffbot")
	require.NoError(t, err)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	_, err = book.allocate("newproj")
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "127.42.0.1=famfolio")
	assert.Contains(t, msg, "127.42.0.2=everstone")
	assert.Contains(t, msg, "127.42.0.3=ffbot")
	assert.Contains(t, msg, "127.42.0.4")
	assert.Contains(t, msg, "127.42.0.20")
	assert.Contains(t, msg, ":22 held by a socket outside daemon state")
	assert.Contains(t, msg, "Remote Login", "error must explicitly disclaim the wildcard *:22 case")
}

// TestAddressBook_ExistingAssignmentNotProbed pins that the idempotent
// path returns the recorded IP without probing: once the project's own
// softnet is up, its own :22 listener answers the probe.
func TestAddressBook_ExistingAssignmentNotProbed(t *testing.T) {
	book := newTestAddressBook(t)
	first, err := book.allocate("a")
	require.NoError(t, err)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	second, err := book.allocate("a")
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

// TestAddressBook_ProbeFailureFailsTheAllocation pins that a probe that
// cannot tell whether ip:22 is held stops the allocation with its
// error: the address is never read as free.
func TestAddressBook_ProbeFailureFailsTheAllocation(t *testing.T) {
	book := newTestAddressBook(t)
	probeIPInUse = func(identity.Config, string) (bool, error) { return false, errors.New("dial helper: no such file") }
	_, err := book.allocate("a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "127.42.0.1:22")
	assert.Contains(t, err.Error(), "dial helper: no such file")
	_, held := book.lookup("a")
	assert.False(t, held, "a failed allocation records no IP")
}

func TestAddressBook_PersistsAcrossReload(t *testing.T) {
	book := newTestAddressBook(t)
	ip1, err := book.allocate("p1")
	require.NoError(t, err)
	ip2, err := book.allocate("p2")
	require.NoError(t, err)

	reloaded, err := loadAddressBook(identity.Prod)
	require.NoError(t, err)
	got1, ok := reloaded.lookup("p1")
	require.True(t, ok)
	assert.Equal(t, ip1, got1)
	got2, ok := reloaded.lookup("p2")
	require.True(t, ok)
	assert.Equal(t, ip2, got2)
	assert.Equal(t, map[string]string{"p1": ip1, "p2": ip2}, reloaded.all())

	ip3, err := reloaded.allocate("p3")
	require.NoError(t, err)
	assert.Equal(t, "127.42.0.3", ip3, "a new allocation skips the reloaded addresses")
}

func TestAddressBook_ReleasePersists(t *testing.T) {
	book := newTestAddressBook(t)
	_, err := book.allocate("a")
	require.NoError(t, err)
	require.NoError(t, book.release("a"))
	reloaded, err := loadAddressBook(identity.Prod)
	require.NoError(t, err)
	_, ok := reloaded.lookup("a")
	assert.False(t, ok, "a release is on disk")
}

func TestAddressBook_ConcurrentAllocationsAreDistinctAndPersisted(t *testing.T) {
	book := newTestAddressBook(t)
	const N = 10
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if _, err := book.allocate(id); err != nil {
				errs <- err
			}
		}(fmt.Sprintf("proj-%d", i))
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("unexpected alloc error: %v", e)
	}
	reloaded, err := loadAddressBook(identity.Prod)
	require.NoError(t, err)
	all := reloaded.all()
	require.Len(t, all, N)
	seen := map[string]bool{}
	for project, ip := range all {
		assert.False(t, seen[ip], "duplicate IP %s (at %s)", ip, project)
		seen[ip] = true
	}
}

func TestAddressBook_MissingFileIsEmpty(t *testing.T) {
	book := newTestAddressBook(t)
	assert.Empty(t, book.all())
	_, err := os.Stat(addressesPath())
	assert.True(t, errors.Is(err, os.ErrNotExist), "loading writes nothing")
}

func TestAddressBook_MalformedFileFailsLoudly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeAddressesFile(t, `{"a": `)
	_, err := loadAddressBook(identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), addressesPath())
}

func TestAddressBook_NonObjectFileFailsLoudly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeAddressesFile(t, `null`)
	_, err := loadAddressBook(identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), addressesPath())
}

func TestAddressBook_UnreadableFileFailsLoudly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// A directory where the file should be: reading it fails with
	// something other than "does not exist".
	require.NoError(t, os.MkdirAll(addressesPath(), 0o700))
	_, err := loadAddressBook(identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), addressesPath())
}

func TestAddressBook_AddressOutsidePoolFailsLoudly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// 127.42.0.21 is the e2e pool's first address, outside prod's.
	writeAddressesFile(t, `{"a": "127.42.0.21"}`)
	_, err := loadAddressBook(identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), addressesPath())
	assert.Contains(t, err.Error(), "127.42.0.21")
}

func TestAddressBook_DuplicateAddressFailsLoudly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeAddressesFile(t, `{"a": "127.42.0.1", "b": "127.42.0.1"}`)
	_, err := loadAddressBook(identity.Prod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), addressesPath())
	assert.Contains(t, err.Error(), "127.42.0.1")
}

func TestAddressBook_FileIs0600(t *testing.T) {
	book := newTestAddressBook(t)
	_, err := book.allocate("a")
	require.NoError(t, err)
	info, err := os.Stat(addressesPath())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestProbeIPInUse_AsksTheHelper pins that the default probe asks the
// identity's root helper to bind ip:22: a helper answering in_use marks
// the slot held.
func TestProbeIPInUse_AsksTheHelper(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "devm-helper-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		got <- line
		_, _ = conn.Write([]byte(`{"ok":false,"error":"bind: address already in use","in_use":true}`))
	}()
	cfg := identity.Prod
	cfg.HelperSocketPath = sock

	inUse, err := probeIPInUseWithHelper(cfg, "127.42.0.5")
	require.NoError(t, err)
	require.True(t, inUse, "the probe did not ask the helper")
	assert.JSONEq(t, `{"op":"bind","ip":"127.42.0.5","port":22,"proto":"tcp"}`, <-got)
}

// itoaSA is a local zero-alloc int→string for the exhaustion test.
func itoaSA(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// releaseProject is the project the release tests start.
const releaseProject = "proj"

// releaseFixture is an operator serving a fake host, whose view of it
// opens on an empty full state. The operator keeps book against that
// view, and records carries every record the view takes, after the
// operator has acted on it.
//
// ended carries the project of each operation the operator ended, once
// the release rule has run for it; advances carries each revision the
// view reached, once the operator has acted on it.
type releaseFixture struct {
	host     *fakeHost
	book     *addressBook
	view     *operatorView
	client   *client.Client
	stop     func()
	records  chan *hostv1.ProjectRecord
	ended    chan string
	advances chan uint64
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	book := newTestAddressBook(t)
	host, hc := newFakeHost(t)
	host.fullState()
	view := runTestView(t, hc)
	keeper := newAddressKeeper(book, view, noListeners)
	ended := make(chan string, 8)
	keeper.ended = func(project string) { ended <- project }
	records := make(chan *hostv1.ProjectRecord, 64)
	view.onRecord(func(rec *hostv1.ProjectRecord, gone bool) {
		if !gone {
			records <- rec
		}
	})
	advances := make(chan uint64, 256)
	view.onAdvance(func(rev uint64) { advances <- rev })

	dir, err := os.MkdirTemp("/tmp", "sapi-release-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	srv := NewServer(filepath.Join(dir, "s.sock"), wire.Build{}, newTestOperatorProxy(t, view.routes(), newFakeBinder()))
	srv.hostClient = hc
	srv.view = view
	srv.addresses = keeper
	ln, err := srv.Listen()
	require.NoError(t, err)
	stop := srv.ServeForTest(t, ln)
	return &releaseFixture{
		host: host, book: book, view: view,
		client: client.NewWithSocket(filepath.Join(dir, "s.sock")), stop: stop, records: records,
		ended: ended, advances: advances,
	}
}

// waitEnded waits for the operator to end an operation on
// releaseProject.
func (f *releaseFixture) waitEnded(t *testing.T) {
	t.Helper()
	select {
	case p := <-f.ended:
		require.Equal(t, releaseProject, p)
	case <-time.After(10 * time.Second):
		t.Fatalf("the operator never ended the operation on %s", releaseProject)
	}
}

// waitView waits for the operator to act on the view reaching the
// host's current revision.
func (f *releaseFixture) waitView(t *testing.T) {
	t.Helper()
	target := f.host.revision()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case rev := <-f.advances:
			if rev >= target {
				return
			}
		case <-timeout:
			t.Fatalf("the view never reached revision %d", target)
		}
	}
}

// waitRecord waits for a record of releaseProject that match accepts.
func (f *releaseFixture) waitRecord(t *testing.T, what string, match func(*hostv1.ProjectRecord) bool) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case rec := <-f.records:
			if rec.GetProject() == releaseProject && match(rec) {
				return
			}
		case <-timeout:
			t.Fatalf("the view never took a record of %s that %s", releaseProject, what)
		}
	}
}

func (f *releaseFixture) start(t *testing.T) *hostv1.StartResult {
	t.Helper()
	res, err := f.client.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: releaseProject, MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	require.NoError(t, err)
	return res
}

// startIPs are the addresses the host's starts were given, in order.
func (f *releaseFixture) startIPs() []string {
	var ips []string
	for _, req := range requestsTo[*hostv1.StartProjectRequest](f.host, hostv1.HostService_StartProject_FullMethodName) {
		ips = append(ips, req.GetProjectIp())
	}
	return ips
}

// boundRecord and unboundRecord are the host's record of releaseProject
// with its address bound, and with none.
func boundRecord() *hostv1.ProjectRecord {
	return &hostv1.ProjectRecord{Project: releaseProject, AddressBound: true}
}

func unboundRecord() *hostv1.ProjectRecord {
	return &hostv1.ProjectRecord{Project: releaseProject}
}

// provisioningStep is a start's event announcing a step.
func provisioningStep() *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Step{Step: &hostv1.Step{Label: "provisioning"}}}
}

// startResult is a start's last event: its result, in state, settled
// at revision settled.
func startResult(state hostv1.StartState, settled uint64) *hostv1.StartEvent {
	return &hostv1.StartEvent{Event: &hostv1.StartEvent_Result{Result: &hostv1.StartResult{State: state, SettledRevision: settled}}}
}

// A stop leaves the host's record unbound, and the operator releases
// the project's address.
func TestRelease_StopReleasesTheAddress(t *testing.T) {
	f := newReleaseFixture(t)
	_, err := f.book.allocate(releaseProject)
	require.NoError(t, err)
	f.host.publish(boundRecord())
	f.waitRecord(t, "is bound", (*hostv1.ProjectRecord).GetAddressBound)
	_, held := f.book.lookup(releaseProject)
	require.True(t, held, "a bound address is kept")

	// What a stop's teardown leaves of the project's address state.
	f.host.publish(unboundRecord())
	f.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })

	_, held = f.book.lookup(releaseProject)
	assert.False(t, held, "the stopped project's address is released")
}

// A project the host no longer holds at all has its address released.
func TestRelease_GoneProjectReleases(t *testing.T) {
	f := newReleaseFixture(t)
	_, err := f.book.allocate(releaseProject)
	require.NoError(t, err)
	gone := make(chan struct{})
	f.view.onRecord(func(rec *hostv1.ProjectRecord, isGone bool) {
		if isGone && rec.GetProject() == releaseProject {
			close(gone)
		}
	})
	f.host.publish(boundRecord())
	f.waitRecord(t, "is bound", (*hostv1.ProjectRecord).GetAddressBound)

	f.host.gone(releaseProject)
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the view never dropped the project")
	}

	_, held := f.book.lookup(releaseProject)
	assert.False(t, held, "a gone project's address is released")
}

// A start that bound the address and then failed rolls back, and the
// operator releases the address.
func TestRelease_FailedStartReleases(t *testing.T) {
	f := newReleaseFixture(t)
	f.host.onStart(func(_ context.Context, _ *hostv1.StartProjectRequest, send func(*hostv1.StartEvent) error) error {
		f.host.publish(boundRecord())
		rolledBack := f.host.publish(unboundRecord())
		return send(startResult(hostv1.StartState_START_STATE_FAILED, rolledBack))
	})

	res := f.start(t)
	require.Equal(t, hostv1.StartState_START_STATE_FAILED, res.GetState())
	f.waitRecord(t, "is unbound after the rollback", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })
	f.stop()

	require.Len(t, f.startIPs(), 1)
	_, held := f.book.lookup(releaseProject)
	assert.False(t, held, "the failed start's address is released")
}

// An unbound record arriving while a start is in flight releases
// nothing: the start has its address and has not bound it yet.
func TestRelease_NotDuringAnInFlightStart(t *testing.T) {
	f := newReleaseFixture(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.host.onStart(func(_ context.Context, _ *hostv1.StartProjectRequest, send func(*hostv1.StartEvent) error) error {
		close(entered)
		<-proceed
		return send(startResult(hostv1.StartState_START_STATE_SUCCEEDED, f.host.revision()))
	})
	done := make(chan *hostv1.StartResult)
	go func() { done <- f.start(t) }()
	<-entered

	f.host.publish(unboundRecord())
	f.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })

	ip, held := f.book.lookup(releaseProject)
	assert.True(t, held, "an in-flight start's address is kept")
	assert.Equal(t, f.startIPs(), []string{ip})
	close(proceed)
	<-done
}

// The operator's first look at the host releases every address the
// host does not report bound, including a project it does not report
// at all.
func TestRelease_UnboundAfterSyncReleases(t *testing.T) {
	f := newReleaseFixture(t)
	_, err := f.book.allocate("unreported")
	require.NoError(t, err)
	ip, err := f.book.allocate(releaseProject)
	require.NoError(t, err)
	f.host.publish(boundRecord())
	f.waitRecord(t, "is bound", (*hostv1.ProjectRecord).GetAddressBound)

	keeper := newAddressKeeper(f.book, f.view, noListeners)
	keeper.applyAll()

	assert.Equal(t, map[string]string{releaseProject: ip}, f.book.all())
}

// settledKeeper is a keeper of a fresh book whose view the test feeds
// by hand. p held no address and the view's record of it, unbound, is
// at revision 5 when its operation begins; the operation's relay ends
// with the host settled at revision 9.
func settledKeeper(t *testing.T) (*addressBook, *operatorView) {
	t.Helper()
	book := newTestAddressBook(t)
	view := newOperatorView(identity.Prod.TLD)
	k := newAddressKeeper(book, view, noListeners)
	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 5})
	_, end, err := k.begin("p")
	require.NoError(t, err)
	settled := uint64(9)
	end(&settled)
	_, held := book.lookup("p")
	require.True(t, held, "the view is behind the settle revision: nothing is decided")
	return book, view
}

// A record older than the operation's settle revision, taken after its
// relay ended, decides nothing, however unbound it says the project is.
func TestRelease_StaleRecordAfterRelayEndReleasesNothing(t *testing.T) {
	book, view := settledKeeper(t)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 7})

	_, held := book.lookup("p")
	assert.True(t, held, "a stale unbound record released the address")
}

// The settling record decides: unbound, as a failed start leaves it,
// the address is released.
func TestRelease_SettlingUnboundRecordReleases(t *testing.T) {
	book, view := settledKeeper(t)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 9})

	_, held := book.lookup("p")
	assert.False(t, held)
}

// The settling record decides: bound, as a started project is, the
// address is kept, until a later record shows it unbound.
func TestRelease_SettlingBoundRecordKeeps(t *testing.T) {
	book, view := settledKeeper(t)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 9, AddressBound: true})
	_, held := book.lookup("p")
	require.True(t, held)

	view.put(&hostv1.ProjectRecord{Project: "p", Revision: 12})
	_, held = book.lookup("p")
	assert.False(t, held)
}

// Revisions are host-wide: once the view has taken the settle revision,
// even in another project's record, p's own record is current and
// decides. An operation that changed nothing of p's ends this way.
func TestRelease_SettledByAnotherProjectsRecord(t *testing.T) {
	book, view := settledKeeper(t)

	view.put(&hostv1.ProjectRecord{Project: "q", Revision: 9})

	_, held := book.lookup("p")
	assert.False(t, held)
}

// A resync's synced carries the revision its full state is as of, which
// settles as well.
func TestRelease_SettledBySynced(t *testing.T) {
	book, view := settledKeeper(t)

	view.resynced(9, map[string]bool{"p": true})

	_, held := book.lookup("p")
	assert.False(t, held)
}

// A full state's records come in no order, so one at the settle
// revision settles nothing until synced: p's own record in that full
// state may still be on its way.
func TestRelease_FullStateRecordsSettleOnlyAtSynced(t *testing.T) {
	book, view := settledKeeper(t)

	view.take(&hostv1.ProjectRecord{Project: "q", Revision: 9}, false)
	_, held := book.lookup("p")
	require.True(t, held, "a full-state record settled p before synced")

	view.take(&hostv1.ProjectRecord{Project: "p", Revision: 9, AddressBound: true}, false)
	view.resynced(9, map[string]bool{"p": true, "q": true})
	_, held = book.lookup("p")
	assert.True(t, held, "p's record in the full state is bound")
}

// A CLI that goes away mid-start leaves the start in flight: the
// operator reads the host's start to its result, so an unbound record
// while the start runs releases nothing, and the start's address stays
// held once it binds and finishes.
func TestRelease_CLIDisconnectKeepsTheStartInFlight(t *testing.T) {
	f := newReleaseFixture(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	running, finish := make(chan struct{}), make(chan struct{})
	f.host.onStart(func(_ context.Context, _ *hostv1.StartProjectRequest, send func(*hostv1.StartEvent) error) error {
		close(entered)
		<-proceed
		if err := send(provisioningStep()); err != nil {
			return err
		}
		close(running)
		<-finish
		bound := f.host.publish(boundRecord())
		return send(startResult(hostv1.StartState_START_STATE_SUCCEEDED, bound))
	})
	ctx, cliDies := context.WithCancel(context.Background())
	cliDone := make(chan error)
	go func() {
		_, err := f.client.StartProject(ctx, &hostv1.StartProjectRequest{Project: releaseProject, MacCwd: "/w"}, func(*hostv1.StartEvent) {})
		cliDone <- err
	}()
	<-entered
	cliDies()
	require.ErrorIs(t, <-cliDone, context.Canceled)
	close(proceed)
	<-running

	f.host.publish(unboundRecord())
	f.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })
	ip, held := f.book.lookup(releaseProject)
	require.True(t, held, "the CLI left, and the running start's address was released")

	close(finish)
	f.waitRecord(t, "is bound", (*hostv1.ProjectRecord).GetAddressBound)
	f.stop()
	after, held := f.book.lookup(releaseProject)
	assert.True(t, held, "the finished start's address was released")
	assert.Equal(t, ip, after)
}

// A CLI that goes away mid-start leaves the operator reading the host's
// start to its result: the start then fails and rolls back, and the
// operator, ending the operation with the result's settle revision,
// releases the address.
func TestRelease_CLIDisconnectThenFailedStartReleases(t *testing.T) {
	f := newReleaseFixture(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	returned := make(chan struct{})
	f.host.onStart(func(_ context.Context, _ *hostv1.StartProjectRequest, send func(*hostv1.StartEvent) error) error {
		defer close(returned)
		if err := send(provisioningStep()); err != nil {
			return err
		}
		f.host.publish(boundRecord())
		close(entered)
		<-proceed
		// The relay to the CLI ends on this event; the operator reads on
		// to the result.
		if err := send(provisioningStep()); err != nil {
			return err
		}
		return send(startResult(hostv1.StartState_START_STATE_FAILED, f.host.revision()))
	})
	ctx, cliDies := context.WithCancel(context.Background())
	cliDone := make(chan error)
	go func() {
		_, err := f.client.StartProject(ctx, &hostv1.StartProjectRequest{Project: releaseProject, MacCwd: "/w"}, func(*hostv1.StartEvent) {})
		cliDone <- err
	}()
	<-entered
	cliDies()
	require.ErrorIs(t, <-cliDone, context.Canceled)
	// Unbound while the start is in flight, before it sends another
	// event: only the start's own end can release the address.
	f.host.publish(unboundRecord())
	f.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })
	_, held := f.book.lookup(releaseProject)
	require.True(t, held, "released while the start was in flight")
	close(proceed)

	<-returned
	f.waitEnded(t)
	f.waitView(t)

	_, held = f.book.lookup(releaseProject)
	assert.False(t, held, "the failed start's address outlived it")
}

// The daemon stopping ends the operator's read of a start the host
// still runs: the operator does not know what the start will bind, so
// it keeps the address, whatever the view says. The next boot's sweep
// frees it if the host does not report it bound.
func TestRelease_DaemonStopKeepsAnInFlightStartsAddress(t *testing.T) {
	f := newReleaseFixture(t)
	entered, proceed := make(chan struct{}), make(chan struct{})
	returned := make(chan struct{})
	f.host.onStart(func(context.Context, *hostv1.StartProjectRequest, func(*hostv1.StartEvent) error) error {
		defer close(returned)
		close(entered)
		<-proceed
		return nil
	})
	cliDone := make(chan struct{})
	go func() {
		defer close(cliDone)
		_, _ = f.client.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: releaseProject, MacCwd: "/w"}, func(*hostv1.StartEvent) {})
	}()
	<-entered
	f.host.publish(unboundRecord())
	f.waitRecord(t, "is unbound", func(rec *hostv1.ProjectRecord) bool { return !rec.GetAddressBound() })

	f.stop()
	f.waitEnded(t)

	_, held := f.book.lookup(releaseProject)
	assert.True(t, held, "the daemon's stop released an address a running start may yet bind")
	close(proceed)
	<-returned
	<-cliDone
}

// A start the host refuses before doing any work carries the settle
// revision, so the operator decides on the address it allocated.
func TestRelease_RefusedStartReleases(t *testing.T) {
	f := newReleaseFixture(t)
	f.host.onStart(func(context.Context, *hostv1.StartProjectRequest, func(*hostv1.StartEvent) error) error {
		return hostapi.WithSettledRevision(status.New(codes.InvalidArgument, `mac_cwd "relative" is not an absolute path`), f.host.revision()).Err()
	})

	_, err := f.client.StartProject(context.Background(), &hostv1.StartProjectRequest{Project: releaseProject, MacCwd: "relative"}, func(*hostv1.StartEvent) {})
	require.ErrorAs(t, err, new(*client.HostInvalidArgument))
	f.waitEnded(t)

	_, held := f.book.lookup(releaseProject)
	assert.False(t, held, "the refused start's address was kept")
}

// A book naming a project the host would refuse to adopt is not one
// the book wrote: loading it fails, naming the file and the project.
func TestAddressBook_InvalidProjectNameFailsLoudly(t *testing.T) {
	for _, name := range []string{"../evil", "a/b", ""} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			body, err := json.Marshal(map[string]string{name: "127.42.0.1"})
			require.NoError(t, err)
			writeAddressesFile(t, string(body))
			_, err = loadAddressBook(identity.Prod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), addressesPath())
			assert.Contains(t, err.Error(), fmt.Sprintf("%q", name))
		})
	}
}

// The book refuses to hold a project name it could not load back.
func TestAddressBook_AllocateRefusesAnInvalidProjectName(t *testing.T) {
	book := newTestAddressBook(t)

	_, err := book.allocate("../evil")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid project id "../evil"`)
	assert.Empty(t, book.all())
	_, statErr := os.Stat(addressesPath())
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "the book wrote its file")
}

// A start or a reconcile of a project the host would refuse is refused
// by the operator, with the host's text, before the book or the host
// sees it.
func TestBegin_InvalidProjectNeverReachesTheBook(t *testing.T) {
	const name = "p,x"
	want := projectname.ValidSessionProject(name)
	require.Error(t, want)
	host := &fakeStartHost{}
	cl, _, book := startTestServerWithBook(t, host)

	_, err := cl.StartProject(t.Context(), &hostv1.StartProjectRequest{Project: name, MacCwd: "/w"}, func(*hostv1.StartEvent) {
		t.Error("no event on a refused start")
	})
	var invalid *client.HostInvalidArgument
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, want.Error(), invalid.Text)

	_, err = cl.ReconcileProject(t.Context(), &hostv1.ReconcileProjectRequest{Project: name, MacCwd: "/w"})
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, want.Error(), invalid.Text)

	assert.Empty(t, host.gotStart, "the host saw the start")
	assert.Empty(t, book.all())
	_, statErr := os.Stat(addressesPath())
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "the book wrote its file")
}

// A move swaps a new address in for the old one, skipping both the old
// address and every other project's, in one persist.
func TestAddressBook_MoveSwapsInANewAddress(t *testing.T) {
	book := newTestAddressBook(t)
	old, err := book.allocate("a")
	require.NoError(t, err)
	other, err := book.allocate("b")
	require.NoError(t, err)

	moved, err := book.move("a", old)

	require.NoError(t, err)
	assert.NotEqual(t, old, moved)
	assert.NotEqual(t, other, moved)
	assert.Equal(t, map[string]string{"a": moved, "b": other}, testAddressBookHere(t).all())
}

// A move that cannot pick a new address leaves the old one held, in
// memory and on disk.
func TestAddressBook_FailedMoveKeepsTheOldAddress(t *testing.T) {
	book := newTestAddressBook(t)
	old, err := book.allocate("a")
	require.NoError(t, err)
	probeIPInUse = func(identity.Config, string) (bool, error) { return false, errors.New("helper down") }

	_, err = book.move("a", old)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "helper down")
	held, ok := book.lookup("a")
	require.True(t, ok, "a failed move dropped the project")
	assert.Equal(t, old, held)
	assert.Equal(t, map[string]string{"a": old}, testAddressBookHere(t).all())
}

// A move of an address the project does not hold changes nothing.
func TestAddressBook_MoveOfAnAddressNotHeldFails(t *testing.T) {
	book := newTestAddressBook(t)
	old, err := book.allocate("a")
	require.NoError(t, err)

	_, err = book.move("a", "127.42.0.9")
	require.Error(t, err)
	_, err = book.move("b", old)
	require.Error(t, err)

	assert.Equal(t, map[string]string{"a": old}, book.all())
}

// readOnlyRuntimeDir makes the book's directory read-only until the test
// ends, so a persist cannot write.
func readOnlyRuntimeDir(t *testing.T) {
	t.Helper()
	dir := identity.Prod.RuntimeDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
}

// A failed persist fails the change and leaves the book as it was.
func TestAddressBook_FailedPersistChangesNothing(t *testing.T) {
	t.Run("allocate", func(t *testing.T) {
		book := newTestAddressBook(t)
		held, err := book.allocate("a")
		require.NoError(t, err)
		readOnlyRuntimeDir(t)

		_, err = book.allocate("b")

		require.Error(t, err)
		assert.Contains(t, err.Error(), addressesPath())
		assert.Equal(t, map[string]string{"a": held}, book.all())
	})
	t.Run("release", func(t *testing.T) {
		book := newTestAddressBook(t)
		held, err := book.allocate("a")
		require.NoError(t, err)
		readOnlyRuntimeDir(t)

		err = book.release("a")

		require.Error(t, err)
		assert.Contains(t, err.Error(), addressesPath())
		assert.Equal(t, map[string]string{"a": held}, book.all())
	})
}
