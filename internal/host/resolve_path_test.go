package host

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeResolvableWorkspace seeds a StateSnapshot with one primary repo
// whose guest path is /home/devm/<label> and whose Mac-side mirror
// path is derivable from mirrorMacDir. Returns both paths so tests
// can compose guest paths and compare against the expected Mac path.
func writeResolvableWorkspace(t *testing.T, projectID, label string) (guestDir, macDir string) {
	t.Helper()
	url := "https://example.com/" + label + ".git"
	primary := true
	require.NoError(t, WriteStateSnapshot(identity.Prod, projectID, StateSnapshot{
		Cfg: schema.Config{
			Project: schema.Project{Name: projectID},
			Repos: map[string]schema.RepoConfig{
				"main": {URL: &url, Primary: &primary},
			},
		},
	}))
	return "/home/devm/" + label, MirrorMacDir(identity.Prod, projectID, label)
}

// TestHandleResolve_InMirror_ReturnsMacPath pins the happy path:
// a POST with a guest path inside a known workspace returns 200 and
// the mapped Mac mirror path on stdout.
func TestHandleResolve_InMirror_ReturnsMacPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	guestDir, macDir := writeResolvableWorkspace(t, "proj", "app")

	body, err := json.Marshal(ResolveRequest{GuestPath: guestDir + "/sub/foo.txt"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader(string(body)))
	handleResolve(rec, req, identity.Prod, "proj")

	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, macDir+"/sub/foo.txt\n", rec.Body.String())
}

// TestHandleResolve_ExactMatchGuestRoot pins that a guest path equal to
// a workspace's root resolves to the storage root itself.
func TestHandleResolve_ExactMatchGuestRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	guestDir, macDir := writeResolvableWorkspace(t, "proj", "app")

	body, _ := json.Marshal(ResolveRequest{GuestPath: guestDir})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader(string(body)))
	handleResolve(rec, req, identity.Prod, "proj")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, macDir+"\n", rec.Body.String())
}

// TestHandleResolve_OutOfMirror_Returns404 pins that a guest path not
// inside any workspace returns 404.
func TestHandleResolve_OutOfMirror_Returns404(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeResolvableWorkspace(t, "proj", "app")

	body, _ := json.Marshal(ResolveRequest{GuestPath: "/tmp/elsewhere/foo.txt"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader(string(body)))
	handleResolve(rec, req, identity.Prod, "proj")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "not inside any known devm workspace")
}

// TestHandleResolve_RelativePath_Returns400 pins that the daemon
// refuses a non-absolute guest path — absolute-path discipline is the
// guest CLI's job, and the daemon fails loud if it's broken.
func TestHandleResolve_RelativePath_Returns400(t *testing.T) {
	body, _ := json.Marshal(ResolveRequest{GuestPath: "relative/foo.txt"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader(string(body)))
	handleResolve(rec, req, identity.Prod, "proj")

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "must be absolute")
}

// TestHandleResolve_NonPOST_Returns405 pins that a casual GET doesn't
// reach the handler's lookup path.
func TestHandleResolve_NonPOST_Returns405(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/resolve", nil)
	handleResolve(rec, req, identity.Prod, "proj")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

// TestHandleResolve_MissingGuestPath_Returns400 pins that an empty
// guest_path field is refused with a message naming the required field.
func TestHandleResolve_MissingGuestPath_Returns400(t *testing.T) {
	body, _ := json.Marshal(ResolveRequest{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader(string(body)))
	handleResolve(rec, req, identity.Prod, "proj")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "guest_path is required")
}

// TestHandleResolve_MalformedBody_Returns400 pins that a body that
// isn't a resolve request is a 400, not a 500.
func TestHandleResolve_MalformedBody_Returns400(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/resolve", strings.NewReader("{not json"))
	handleResolve(rec, req, identity.Prod, "proj")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// TestServeGuestAPIListener_ResolveRouteRegistered pins that the
// per-project guest-API mux wires /resolve to handleResolve. Without
// the route registration, Go's default mux would return 404 with the
// string "404 page not found" — our handler's 404 body starts with
// "resolve:". The distinction proves the route is reachable.
func TestServeGuestAPIListener_ResolveRouteRegistered(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeResolvableWorkspace(t, "proj", "app")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	// tr and locks are nil — none of the handlers invoked below touch
	// them, so the listener builds the mux and blocks on Serve.
	go serveGuestAPIListener(ln, identity.Prod, NewStateCache(), nil, nil, &StartStopRegistry{}, newRecipesCache(t.TempDir(), ""), nil, "proj")

	endpoint := "http://" + ln.Addr().String() + "/resolve"
	body, _ := json.Marshal(ResolveRequest{GuestPath: "/tmp/not-a-workspace/foo"})
	resp, err := http.Post(endpoint, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusNotFound, resp.StatusCode,
		"expected handler's 404 (path not in any workspace), got %d body=%q", resp.StatusCode, string(respBody))
	assert.Contains(t, string(respBody), "resolve:",
		"body = %q — route-not-registered would be %q", string(respBody), "404 page not found\n")
}

// TestHandleResolve_OnlyTheListenersProject pins that a guest resolves
// paths against its own project only: another project mirroring the
// same label is never consulted, so its Mac path is never revealed.
func TestHandleResolve_OnlyTheListenersProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	guestDir, _ := writeResolvableWorkspace(t, "other", "app")
	_, mine := writeResolvableWorkspace(t, "proj", "app")

	post := func(guestPath string) *httptest.ResponseRecorder {
		body, err := json.Marshal(ResolveRequest{GuestPath: guestPath})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		handleResolve(rec, httptest.NewRequest(http.MethodPost, "/resolve", bytes.NewReader(body)), identity.Prod, "proj")
		return rec
	}
	rec := post(guestDir + "/f")
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, mine+"/f\n", rec.Body.String())

	_, otherOnly := writeResolvableWorkspace(t, "other", "secret")
	rec = post("/home/devm/secret/f")
	assert.Equal(t, http.StatusNotFound, rec.Code, "body=%s", rec.Body.String())
	assert.NotContains(t, rec.Body.String(), otherOnly)
}

// TestHandleResolve_DotDotOutsideMirrorIs404 pins that ".." cannot
// carry a resolve outside the mirror the guest path starts in.
func TestHandleResolve_DotDotOutsideMirrorIs404(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	guestDir, _ := writeResolvableWorkspace(t, "proj", "app")
	body, err := json.Marshal(ResolveRequest{GuestPath: guestDir + "/../../../etc/passwd"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	handleResolve(rec, httptest.NewRequest(http.MethodPost, "/resolve", bytes.NewReader(body)), identity.Prod, "proj")
	assert.Equal(t, http.StatusNotFound, rec.Code, "body=%s", rec.Body.String())
}
