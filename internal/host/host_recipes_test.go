package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/recipes"
	"github.com/mdubb86/devm/internal/schema"
)

// recipesTestHost serves a host that keeps rc as its recipes cache,
// and returns its client.
func recipesTestHost(t *testing.T, rc *recipesCache) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{reg: &StartStopRegistry{}, recipes: rc})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// noReleases is a releases endpoint that fails the test when asked.
func noReleases(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected releases request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "no releases in this test", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/releases"
}

// oneRelease is a releases endpoint offering one recipes release,
// version, whose recipes.db is the file at dbPath.
func oneRelease(t *testing.T, version, dbPath string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"tag_name":"` + version + `","assets":[{"name":"recipes.db","browser_download_url":"http://` + r.Host + `/recipes.db"}]}]`))
		case "/recipes.db":
			http.ServeFile(w, r, dbPath)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/releases"
}

// freshFixtureCache is a cache dir holding buildRecipesFixture's
// database, checked just now so the lazy sync asks for nothing.
func freshFixtureCache(t *testing.T) string {
	t.Helper()
	dir := filepath.Dir(buildRecipesFixture(t))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "recipes.lastcheck"),
		[]byte(time.Now().Format(time.RFC3339)), 0o644))
	return dir
}

// fixtureHost is a host whose cache is a fresh buildRecipesFixture.
func fixtureHost(t *testing.T) hostv1.HostServiceClient {
	t.Helper()
	return recipesTestHost(t, newRecipesCache(freshFixtureCache(t), noReleases(t)))
}

// recipesList is the host's recipes, of category when it is set.
func recipesList(t *testing.T, hc hostv1.HostServiceClient, category *string) ([]*hostv1.Recipe, error) {
	t.Helper()
	resp, err := hc.RecipesList(t.Context(), &hostv1.RecipesListRequest{Category: category})
	return resp.GetRecipes(), err
}

// recipesSync syncs the host's recipes cache.
func recipesSync(t *testing.T, hc hostv1.HostServiceClient) (*hostv1.RecipesSyncResponse, error) {
	t.Helper()
	return hc.RecipesSync(t.Context(), &hostv1.RecipesSyncRequest{})
}

// recipesStatus is the host's recipes cache status.
func recipesStatus(t *testing.T, hc hostv1.HostServiceClient) *hostv1.RecipesStatusResponse {
	t.Helper()
	got, err := hc.RecipesStatus(t.Context(), &hostv1.RecipesStatusRequest{})
	require.NoError(t, err)
	return got
}

func TestRecipesList_ByName(t *testing.T) {
	hc := fixtureHost(t)
	got, err := recipesList(t, hc, nil)
	require.NoError(t, err)
	var names []string
	for _, r := range got {
		names = append(names, r.GetName())
	}
	assert.Equal(t, []string{"tool/ai/claude", "tool/bar", "tool/foo"}, names)
	assert.True(t, proto.Equal(&hostv1.Recipe{
		Name: "tool/foo", Category: "tool", DisplayName: "Foo", Description: "Foo tool",
		Keywords: "foo", Since: "recipes-v2.0.0",
	}, got[2]), "got %v", got[2])
}

func TestRecipesList_Category(t *testing.T) {
	hc := fixtureHost(t)
	got, err := recipesList(t, hc, proto.String("ai"))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "tool/ai/claude", got[0].GetName())
}

func TestRecipesSearch_Hits(t *testing.T) {
	hc := fixtureHost(t)
	got, err := hc.RecipesSearch(t.Context(), &hostv1.RecipesSearchRequest{Term: "nested", Limit: proto.Int64(20)})
	require.NoError(t, err)
	require.Len(t, got.GetRecipes(), 1)
	assert.Equal(t, "tool/ai/claude", got.GetRecipes()[0].GetName())
	assert.Equal(t, "Nested-name recipe", got.GetRecipes()[0].GetDescription())
}

// A search that names no limit answers the default one; a limit that
// is not positive is the user's mistake, a 400.
func TestRecipesSearch_Limit(t *testing.T) {
	hc := fixtureHost(t)
	got, err := hc.RecipesSearch(t.Context(), &hostv1.RecipesSearchRequest{Term: "nested"})
	require.NoError(t, err)
	require.Len(t, got.GetRecipes(), 1)

	_, err = hc.RecipesSearch(t.Context(), &hostv1.RecipesSearchRequest{Term: "nested", Limit: proto.Int64(0)})
	requireStatus(t, err, codes.InvalidArgument, `recipes: search "nested": the limit must be positive, not 0`)
}

// A term the search cannot parse is the user's mistake: a 400 with
// SQLite's reason, not a daemon failure.
func TestRecipesSearch_UnparsableTermIsInvalidArgument(t *testing.T) {
	hc := fixtureHost(t)
	_, err := hc.RecipesSearch(t.Context(), &hostv1.RecipesSearchRequest{Term: "node.js"})
	requireStatus(t, err, codes.InvalidArgument, `recipes: search "node.js": invalid search term: SQL logic error: fts5: syntax error near "." (1)`)
}

func TestRecipesGet_Content(t *testing.T) {
	hc := fixtureHost(t)
	got, err := hc.RecipesGet(t.Context(), &hostv1.RecipesGetRequest{Name: "tool/foo"})
	require.NoError(t, err)
	assert.Equal(t, "# foo body", got.GetContent())
}

func TestRecipesGet_UnknownIsNotFound(t *testing.T) {
	hc := fixtureHost(t)
	_, err := hc.RecipesGet(t.Context(), &hostv1.RecipesGetRequest{Name: "tool/nope"})
	requireStatus(t, err, codes.NotFound, "recipe not found: tool/nope")
}

func TestRecipesAssetList_ByPath(t *testing.T) {
	hc := fixtureHost(t)
	resp, err := hc.RecipesAssetList(t.Context(), &hostv1.RecipesAssetListRequest{Name: "tool/foo"})
	require.NoError(t, err)
	got := resp.GetAssets()
	var paths []string
	for _, a := range got {
		paths = append(paths, a.GetPath())
		assert.Equal(t, uint32(0o644), a.GetMode())
	}
	assert.Equal(t, []string{"blob.bin", "data.json", "data.sh", "data.yaml", "skills/one.md"}, paths)
	assert.Equal(t, int64(4), got[0].GetSize())

	_, err = hc.RecipesAssetList(t.Context(), &hostv1.RecipesAssetListRequest{Name: "tool/nope"})
	requireStatus(t, err, codes.NotFound, "recipe not found: tool/nope")
}

func TestRecipesAssetGet_Bytes(t *testing.T) {
	hc := fixtureHost(t)
	got, err := hc.RecipesAssetGet(t.Context(), &hostv1.RecipesAssetGetRequest{Name: "tool/foo", Path: "blob.bin"})
	require.NoError(t, err)
	assert.Equal(t, []byte{0x00, 0x01, 0x02, 0xff}, got.GetContent())

	_, err = hc.RecipesAssetGet(t.Context(), &hostv1.RecipesAssetGetRequest{Name: "tool/foo", Path: "skills/two.md"})
	requireStatus(t, err, codes.NotFound, "asset not found: skills/two.md in tool/foo")
}

func TestRecipesAssetGet_InvalidPath(t *testing.T) {
	hc := fixtureHost(t)
	_, err := hc.RecipesAssetGet(t.Context(), &hostv1.RecipesAssetGetRequest{Name: "tool/foo", Path: "../x"})
	requireStatus(t, err, codes.InvalidArgument, `invalid asset path: unsafe segment in "../x"`)
}

// With no cache, and a lazy sync that cannot reach the releases
// endpoint, a read is refused with how to get a cache.
func TestRecipesList_NoCacheIsRefused(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	dir := t.TempDir()
	hc := recipesTestHost(t, newRecipesCache(dir, down.URL+"/releases"))
	_, err := recipesList(t, hc, nil)
	requireStatus(t, err, codes.FailedPrecondition, "no cached recipes — run `devm recipes sync`")
	assert.NoFileExists(t, filepath.Join(dir, "recipes.db"), "a read must not leave an empty database behind")
}

// A cache last checked over a day ago is refreshed before a read.
func TestRecipesList_LazySyncsAStaleCache(t *testing.T) {
	src := buildRecipesFixture(t)
	rc := newRecipesCache(t.TempDir(), oneRelease(t, "recipes-v2.0.0", src))
	hc := recipesTestHost(t, rc)
	got, err := recipesList(t, hc, nil)
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

func TestRecipesSync_DownloadsThenUpToDate(t *testing.T) {
	src := buildRecipesFixture(t)
	dir := t.TempDir()
	hc := recipesTestHost(t, newRecipesCache(dir, oneRelease(t, "recipes-v2.0.0", src)))

	got, err := recipesSync(t, hc)
	require.NoError(t, err)
	assert.Equal(t, "recipes-v2.0.0", got.GetVersion())
	assert.True(t, got.GetDownloaded())
	assert.FileExists(t, filepath.Join(dir, "recipes.db"))

	got, err = recipesSync(t, hc)
	require.NoError(t, err)
	assert.Equal(t, "recipes-v2.0.0", got.GetVersion())
	assert.False(t, got.GetDownloaded())
}

func TestRecipesSync_FailureIsAnError(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	hc := recipesTestHost(t, newRecipesCache(t.TempDir(), down.URL+"/releases"))
	_, err := recipesSync(t, hc)
	require.Error(t, err)
	assert.Contains(t, status.Convert(err).Message(), "recipes sync: releases endpoint returned 503")
}

func TestRecipesStatus_Cached(t *testing.T) {
	dir := freshFixtureCache(t)
	hc := recipesTestHost(t, newRecipesCache(dir, noReleases(t)))
	got := recipesStatus(t, hc)
	assert.True(t, proto.Equal(&hostv1.RecipesStatusResponse{
		CacheDir: dir, Cached: true, Version: proto.String("recipes-v2.0.0"),
	}, got), "got %v", got)
}

func TestRecipesStatus_NoCache(t *testing.T) {
	dir := t.TempDir()
	hc := recipesTestHost(t, newRecipesCache(dir, noReleases(t)))
	got := recipesStatus(t, hc)
	assert.True(t, proto.Equal(&hostv1.RecipesStatusResponse{CacheDir: dir}, got), "got %v", got)
}

// The guest's /recipes/* routes read the cache the host's recipes calls
// keep: what a sync downloads, the guest sees.
func TestRecipesGuestRoutesShareTheHostCache(t *testing.T) {
	src := buildRecipesFixture(t)
	rc := newRecipesCache(t.TempDir(), oneRelease(t, "recipes-v2.0.0", src))
	hc := recipesTestHost(t, rc)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go serveGuestAPIListener(ln, identity.Prod, NewStateCache(), nil, nil, &StartStopRegistry{}, rc, nil, "proj")

	_, err = recipesSync(t, hc)
	require.NoError(t, err)

	resp, err := http.Get("http://" + ln.Addr().String() + "/recipes/list")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var items []recipeListItem
	require.NoError(t, json.Unmarshal(body, &items))
	assert.Len(t, items, 3)
}

// The recipes cache sits in the runtime dir under a name no project may
// take, which purge never treats as a project's.
func TestRecipesCacheDir_IsReserved(t *testing.T) {
	dir := identity.Prod.RecipesCacheDir()
	assert.Equal(t, identity.Prod.RuntimeDir(), filepath.Dir(dir))
	assert.True(t, schema.ReservedProjectIDs[filepath.Base(dir)], "%s is not a reserved project id", filepath.Base(dir))
}

// gatedSyncer is a sync that counts the syncs running in it and holds
// each until release closes.
type gatedSyncer struct {
	mu      sync.Mutex
	running int
	release chan struct{}
}

func (g *gatedSyncer) Sync(context.Context, bool) (recipes.SyncResult, error) {
	g.mu.Lock()
	g.running++
	g.mu.Unlock()
	<-g.release
	g.mu.Lock()
	g.running--
	g.mu.Unlock()
	return recipes.SyncResult{Version: "v", Downloaded: true}, nil
}

func (g *gatedSyncer) inSync() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running
}

// Two syncs at once run one after the other: they share one download
// file. synctest.Wait returns once both goroutines are blocked, so the
// second has reached the cache's sync and waits there, not in the
// download.
func TestRecipesSync_OneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := &gatedSyncer{release: make(chan struct{})}
		rc := newRecipesCache(t.TempDir(), "")
		rc.syncer = g
		done := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := rc.sync(ctx, false)
				done <- err
			}()
		}
		synctest.Wait()
		assert.Equal(t, 1, g.inSync(), "both syncs ran the download at once")
		close(g.release)
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	})
}

// A sync waiting for another gives up when its caller does, without
// running.
func TestRecipesSync_WaitingSyncEndsWithItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gatedSyncer{release: make(chan struct{})}
		rc := newRecipesCache(t.TempDir(), "")
		rc.syncer = g
		first := make(chan error, 1)
		go func() {
			_, err := rc.sync(context.Background(), false)
			first <- err
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		second := make(chan error, 1)
		go func() {
			_, err := rc.sync(ctx, false)
			second <- err
		}()
		synctest.Wait()
		cancel()
		assert.ErrorIs(t, <-second, context.Canceled)
		assert.Equal(t, 1, g.inSync())
		close(g.release)
		require.NoError(t, <-first)
	})
}

// A daily refresh that cannot reach the releases endpoint is logged as
// a failure; the read goes on with the cache as it is.
func TestRecipesList_RefreshFailureIsLogged(t *testing.T) {
	logged := captureDaemonErrors(t)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	dir := filepath.Dir(buildRecipesFixture(t)) // no lastcheck: stale
	hc := recipesTestHost(t, newRecipesCache(dir, down.URL+"/releases"))

	got, err := recipesList(t, hc, nil)
	require.NoError(t, err)
	assert.Len(t, got, 3)
	assert.Contains(t, logged.String(), "recipes: refresh the cache: recipes sync: releases endpoint returned 503")
}

// A cache whose database cannot be read is reported with why, not as
// no cache.
func TestRecipesStatus_CorruptCache(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "recipes.db"), []byte("not a database, long enough to be read as a header"), 0o644))
	hc := recipesTestHost(t, newRecipesCache(dir, noReleases(t)))
	got := recipesStatus(t, hc)
	assert.True(t, got.GetCached())
	assert.Nil(t, got.Version)
	assert.Contains(t, got.GetError(), "file is not a database")
}

// A database with no version is reported with why.
func TestRecipesStatus_NoVersion(t *testing.T) {
	dir := freshFixtureCache(t)
	db, err := sql.Open("sqlite", filepath.Join(dir, "recipes.db"))
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM meta WHERE key = 'version'`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	hc := recipesTestHost(t, newRecipesCache(dir, noReleases(t)))
	got := recipesStatus(t, hc)
	assert.True(t, got.GetCached())
	assert.Nil(t, got.Version)
	assert.Equal(t, "read its version: sql: no rows in result set", got.GetError())
}
