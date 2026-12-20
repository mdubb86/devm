package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// popFixture is a host whose pop requests go to its watchers, and a
// client of it.
type popFixture struct {
	hub    *watchHub
	pops   *popRequests
	client hostv1.HostServiceClient
}

func newPopFixture(t *testing.T) *popFixture {
	t.Helper()
	hub := newTestHub()
	f := &popFixture{hub: hub, pops: newPopRequests(hub)}
	client, closeFn, err := Dial(&hostService{watch: hub, pops: f.pops})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeFn()) })
	f.client = client
	return f
}

// popAnswers is what a watcher of a popFixture's host was asked to
// open, in order.
type popAnswers struct {
	mu   sync.Mutex
	urls []string
}

func (a *popAnswers) asked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.urls...)
}

// answering watches f's host until the test ends, as the operator
// does, and answers each pop request it reads: opened, or with
// openErr when it is set.
func (f *popFixture) answering(t *testing.T, openErr *string) (*popFixture, *popAnswers) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := f.client.Watch(ctx, &hostv1.WatchRequest{})
	require.NoError(t, err)
	for {
		ev, err := stream.Recv()
		require.NoError(t, err)
		if ev.GetSynced() != nil {
			break
		}
	}
	answers := &popAnswers{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			ev, err := stream.Recv()
			if err != nil {
				return
			}
			pop := ev.GetPop()
			if pop == nil {
				continue
			}
			answers.mu.Lock()
			answers.urls = append(answers.urls, pop.GetUrl())
			answers.mu.Unlock()
			if _, err := f.client.PopResult(ctx, &hostv1.PopResultRequest{Id: pop.GetId(), Error: openErr}); err != nil && ctx.Err() == nil {
				t.Errorf("answer pop %d: %v", pop.GetId(), err)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return f, answers
}

// pop is a guest's POST /pop of body to project myproj on f's host.
func (f *popFixture) pop(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.request(t, http.MethodPost, body)
}

func (f *popFixture) request(t *testing.T, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/pop", strings.NewReader(body))
	handlePop(rec, req, identity.Prod, f.pops, "myproj")
	return rec
}

func popBody(t *testing.T, req PopRequest) string {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	return string(body)
}

func TestHandlePop_Default_OpensFilestashViewURL(t *testing.T) {
	f, answers := newPopFixture(t).answering(t, nil)
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/foo.html"}))

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, []string{"https://files.myproj.test/view/home/devm/foo.html"}, answers.asked(), "the operator is asked to open the URL, once")
	assert.Equal(t, "https://files.myproj.test/view/home/devm/foo.html\n", rec.Body.String())
}

func TestHandlePop_IsHTML_RoutesToPreview(t *testing.T) {
	f, answers := newPopFixture(t).answering(t, nil)
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/x.html", IsHTML: true}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"https://preview.myproj.test/home/devm/x.html"}, answers.asked())
}

func TestHandlePop_IsDir_RoutesToFilestashListing(t *testing.T) {
	f, answers := newPopFixture(t).answering(t, nil)
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/dir", IsDir: true}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"https://files.myproj.test/files/home/devm/dir/"}, answers.asked())
}

// TestHandlePop_IgnoresUnknownFields: the JSON decoder tolerates fields
// not on PopRequest (default behavior). A client sending an extra key
// still gets its pop served — guards against a stale client locking
// out the daemon after a schema trim.
func TestHandlePop_IgnoresUnknownFields(t *testing.T) {
	f, answers := newPopFixture(t).answering(t, nil)
	rec := f.pop(t, `{"guest_path":"/home/devm/foo.html","leftover":"ignored","bogus":42}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"https://files.myproj.test/view/home/devm/foo.html"}, answers.asked())
}

// An opened URL is logged once, with its project; the e2e pop tests
// read this line.
func TestPop_OpenedIsLoggedWithTheProject(t *testing.T) {
	logged := captureLog(t)
	f, _ := newPopFixture(t).answering(t, nil)
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/notes.txt"}))

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, 1, strings.Count(logged.String(), "opened https://files.myproj.test/view/home/devm/notes.txt"), "the open is logged once: %s", logged.String())
	assert.Contains(t, logged.String(), "host: pop: opened https://files.myproj.test/view/home/devm/notes.txt (project myproj)")
}

// An open the operator failed reaches the guest with its reason, and
// is logged once, with the project.
func TestPop_OpenFailureReachesTheGuest(t *testing.T) {
	daemonErrs := captureDaemonErrors(t)
	f, _ := newPopFixture(t).answering(t, proto.String("no application can open it"))
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/notes.txt"}))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "pop: open failed: no application can open it\n", rec.Body.String())
	assert.Contains(t, daemonErrs.String(), "pop: open https://files.myproj.test/view/home/devm/notes.txt: no application can open it")
	assert.Equal(t, 1, strings.Count(daemonErrs.String(), "no application can open it"), "the failure is logged once: %s", daemonErrs.String())
}

func TestHandlePop_RejectsNonPOST(t *testing.T) {
	rec := newPopFixture(t).request(t, http.MethodGet, "")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestHandlePop_RejectsRelativePath(t *testing.T) {
	rec := newPopFixture(t).pop(t, popBody(t, PopRequest{GuestPath: "relative/foo.html"}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "must be absolute")
}

func TestHandlePop_RejectsMissingPath(t *testing.T) {
	rec := newPopFixture(t).pop(t, popBody(t, PopRequest{}))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// With no watcher connected, nothing could open the URL: the guest is
// answered at once.
func TestPop_NoOperatorFailsAtOnce(t *testing.T) {
	f := newPopFixture(t)
	daemonErrs := captureDaemonErrors(t)
	began := time.Now()
	rec := f.pop(t, popBody(t, PopRequest{GuestPath: "/home/devm/foo.html"}))
	assert.Less(t, time.Since(began), 100*time.Millisecond)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "pop: no devm operator is connected\n", rec.Body.String())
	assert.Contains(t, daemonErrs.String(), "no devm operator is connected")
}

// A watcher that got the request and goes away before answering keeps
// the guest waiting only until the timeout; the host then forgets the
// request.
func TestPop_OperatorGoneMidRequestFailsWithinTimeout(t *testing.T) {
	f := newPopFixture(t)
	assert.Equal(t, "25s", f.pops.timeout.String(), "production waits 25s, under the guest client's 30s")
	f.pops.timeout = time.Second
	_, sub := f.hub.subscribe()
	daemonErrs := captureDaemonErrors(t)

	body := popBody(t, PopRequest{GuestPath: "/home/devm/foo.html"})
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- f.pop(t, body) }()
	ev := <-sub.events
	require.NotNil(t, ev.GetPop(), "the watcher got the request: %v", ev)
	assert.Equal(t, "https://files.myproj.test/view/home/devm/foo.html", ev.GetPop().GetUrl())
	f.hub.unsubscribe(sub)

	rec := <-answered
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "pop: the devm operator did not answer within 1s\n", rec.Body.String())
	assert.Contains(t, daemonErrs.String(), "did not answer within 1s")
	_, err := f.client.PopResult(t.Context(), &hostv1.PopResultRequest{Id: ev.GetPop().GetId()})
	assert.Equal(t, codes.NotFound, status.Code(err), "err: %v", err)
}

// A guest that stops waiting ends its request; the host forgets it.
func TestPop_GuestGoneForgetsTheRequest(t *testing.T) {
	f := newPopFixture(t)
	_, sub := f.hub.subscribe()
	defer f.hub.unsubscribe(sub)
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/pop", strings.NewReader(popBody(t, PopRequest{GuestPath: "/home/devm/foo.html"})))
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		handlePop(httptest.NewRecorder(), req, identity.Prod, f.pops, "myproj")
	}()
	id := (<-sub.events).GetPop().GetId()
	cancel()
	<-returned

	_, err := f.client.PopResult(t.Context(), &hostv1.PopResultRequest{Id: id})
	assert.Equal(t, codes.NotFound, status.Code(err), "err: %v", err)
}

// The first answer settles a request and the host forgets it: a second
// answer, like one for an id it never sent, is NotFound.
func TestPopResult_UnknownIDIsNotFound(t *testing.T) {
	f := newPopFixture(t)
	_, err := f.client.PopResult(t.Context(), &hostv1.PopResultRequest{Id: 99})
	assert.Equal(t, codes.NotFound, status.Code(err), "err: %v", err)

	_, sub := f.hub.subscribe()
	defer f.hub.unsubscribe(sub)
	body := popBody(t, PopRequest{GuestPath: "/home/devm/foo.html"})
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- f.pop(t, body) }()
	id := (<-sub.events).GetPop().GetId()
	_, err = f.client.PopResult(t.Context(), &hostv1.PopResultRequest{Id: id})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, (<-answered).Code)
	_, err = f.client.PopResult(t.Context(), &hostv1.PopResultRequest{Id: id})
	assert.Equal(t, codes.NotFound, status.Code(err), "err: %v", err)
}

func TestResolvePopTarget_Default_BuildsFilestashViewURL(t *testing.T) {
	got := resolvePopTarget(identity.Prod, "proj", "/home/devm/path/with spaces.txt", false, false)
	assert.Equal(t, "https://files.proj.test/view/home/devm/path/with%20spaces.txt", got)
}

func TestPopTargetURL_UsesTLDFromIdentity(t *testing.T) {
	assert.Equal(t, "https://files.proj.e2e.test/view/a/b", popTargetURL(identity.E2E, "proj", "/a/b", false, false))
	assert.Equal(t, "https://files.proj.test/view/a/b", popTargetURL(identity.Prod, "proj", "/a/b", false, false))
}

func TestPopTargetURL_HTMLGoesToPreview(t *testing.T) {
	cfg := identity.Config{TLD: "test"}
	u := popTargetURL(cfg, "sewtrue", "/home/devm/sewtrue/sketch/index.html", false, true)
	assert.Equal(t, "https://preview.sewtrue.test/home/devm/sewtrue/sketch/index.html", u)
}

func TestPopTargetURL_DirectoryGoesToFilestashListing(t *testing.T) {
	cfg := identity.Config{TLD: "test"}
	u := popTargetURL(cfg, "sewtrue", "/home/devm/sewtrue", true, false)
	assert.Equal(t, "https://files.sewtrue.test/files/home/devm/sewtrue/", u)
}

func TestPopTargetURL_OtherFileGoesToFilestashView(t *testing.T) {
	cfg := identity.Config{TLD: "test"}
	u := popTargetURL(cfg, "sewtrue", "/home/devm/sewtrue/image.png", false, false)
	assert.Equal(t, "https://files.sewtrue.test/view/home/devm/sewtrue/image.png", u)
}

// A caller that mis-classifies a path as both must still get a page, not a listing.
func TestPopTargetURL_HTMLWinsOverIsDirConflict(t *testing.T) {
	cfg := identity.Config{TLD: "test"}
	u := popTargetURL(cfg, "sewtrue", "/home/devm/sewtrue/sketch/index.html", true, true)
	assert.Equal(t, "https://preview.sewtrue.test/home/devm/sewtrue/sketch/index.html", u)
}
