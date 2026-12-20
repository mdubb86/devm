package main

import (
	"bytes"
	"context"
	"database/sql"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/recipes"
)

// buildAssetFixture writes a recipes cache holding the given recipes
// and their assets (mode 0o644), as buildRecipesCache does. A nil
// fixtures map creates only the empty schema (no recipe rows).
func buildAssetFixture(t *testing.T, fixtures map[string]map[string][]byte) string {
	t.Helper()
	var rows []fixtureRecipe
	for name, assets := range fixtures {
		rows = append(rows, fixtureRecipe{name: name, category: "tool", display: name, assets: assets})
	}
	return buildRecipesCache(t, rows)
}

// fixtureRecipe is one recipe row of a test cache.
type fixtureRecipe struct {
	name, category, display, desc, keywords, content string
	since                                            *string
	assets                                           map[string][]byte
}

// buildRecipesCache serves a test daemon and writes rows as a recipes
// DB at version recipes-v2.0.0 in its host's recipes cache, with a fresh
// recipes.lastcheck so the lazy daily sync makes no HTTP call. It
// returns the cache dir.
func buildRecipesCache(t *testing.T, rows []fixtureRecipe) string {
	t.Helper()
	dir := serveRecipesDaemon(t, noReleasesURL(t))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	db, err := sql.Open("sqlite", filepath.Join(dir, "recipes.db"))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, recipes.InitSchema(ctx, db))
	_, err = db.ExecContext(ctx, `INSERT INTO meta VALUES ('version', 'recipes-v2.0.0')`)
	require.NoError(t, err)
	for _, r := range rows {
		_, err := db.ExecContext(ctx,
			`INSERT INTO recipes(name, category, display_name, description, keywords, content, since, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 1)`,
			r.name, r.category, r.display, r.desc, r.keywords, r.content, r.since)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx,
			`INSERT INTO recipes_fts(name, display_name, description, keywords, content) VALUES (?, ?, ?, ?, ?)`,
			r.name, r.display, r.desc, r.keywords, r.content)
		require.NoError(t, err)
		for path, content := range r.assets {
			_, err := db.ExecContext(ctx,
				`INSERT INTO assets(recipe_name, path, content, size, mode) VALUES (?, ?, ?, ?, ?)`,
				r.name, path, content, int64(len(content)), 0o644)
			require.NoError(t, err)
		}
	}
	require.NoError(t, db.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "recipes.lastcheck"),
		[]byte(time.Now().Format(time.RFC3339)), 0o644))
	return dir
}

// serveRecipesDaemon serves a test daemon whose host syncs its recipes
// cache from releasesURL (DEVM_RECIPES_URL), and returns that cache's
// dir, the identity's under the test's HOME.
func serveRecipesDaemon(t *testing.T, releasesURL string) string {
	t.Helper()
	t.Setenv("DEVM_RECIPES_URL", releasesURL)
	startResolveDaemon(t)
	return identity.Prod.RecipesCacheDir()
}

// noReleasesURL is a releases endpoint that fails the test when asked:
// the test has nothing to sync.
func noReleasesURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected releases request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "no releases in this test", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/releases"
}

// releasesServer serves one recipes release, version, whose recipes.db
// is the file at dbPath.
func releasesServer(t *testing.T, version, dbPath string) string {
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

// runRootCmd invokes rootCmd with args, capturing os.Stdout, where the
// recipes commands write, and stderr. rootCmd has SilenceErrors=true so
// any RunE-returned error surfaces only via the return value; the CLI's
// main() prints it to os.Stderr, and tests check err.Error() to reason
// about that text.
func runRootCmd(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var errBuf bytes.Buffer
	rootCmd.SetErr(&errBuf)
	rootCmd.SetArgs(args)
	t.Cleanup(func() {
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		require.NoError(t, recipesListCmd.Flags().Set("category", ""))
		require.NoError(t, recipesListCmd.Flags().Set("json", "false"))
		require.NoError(t, recipesSearchCmd.Flags().Set("limit", "20"))
	})
	stdout = captureStdout(t, func() { err = rootCmd.Execute() })
	return stdout, errBuf.String(), err
}

// listFixture is a cache of three recipes in two categories, one with
// no since.
func listFixture(t *testing.T) {
	t.Helper()
	since := "recipes-v1.0.0"
	buildRecipesCache(t, []fixtureRecipe{
		{name: "lang/go", category: "lang", display: "Go", desc: "Go toolchain", keywords: "golang", content: "# Go\n\nInstall go.\n\n\n", since: &since},
		{name: "db/postgres", category: "db", display: "Postgres", desc: "PostgreSQL server", keywords: "sql", content: "# Postgres"},
		{name: "lang/uv", category: "lang", display: "uv", desc: "Python via uv", keywords: "python", content: "# uv", since: &since},
	})
}

func TestRecipesList_GroupedByCategory(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "list")
	require.NoError(t, err)
	assert.Equal(t, "DB\n"+
		"  db/postgres                    PostgreSQL server\n"+
		"\n"+
		"LANG\n"+
		"  lang/go                        Go toolchain\n"+
		"  lang/uv                        Python via uv\n"+
		"\n", stdout)
}

func TestRecipesList_Category(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "list", "--category", "db")
	require.NoError(t, err)
	assert.Equal(t, "DB\n  db/postgres                    PostgreSQL server\n\n", stdout)
}

func TestRecipesList_JSON(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "list", "--json")
	require.NoError(t, err)
	assert.Equal(t, `[{"Name":"db/postgres","Category":"db","DisplayName":"Postgres","Description":"PostgreSQL server","Keywords":"sql","Content":"","Since":""},`+
		`{"Name":"lang/go","Category":"lang","DisplayName":"Go","Description":"Go toolchain","Keywords":"golang","Content":"","Since":"recipes-v1.0.0"},`+
		`{"Name":"lang/uv","Category":"lang","DisplayName":"uv","Description":"Python via uv","Keywords":"python","Content":"","Since":"recipes-v1.0.0"}]`+"\n", stdout)
}

func TestRecipesList_JSONEmpty(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "list", "--json", "--category", "none")
	require.NoError(t, err)
	assert.Equal(t, "null\n", stdout)
}

// With no cache and a releases endpoint that cannot be reached, the
// lazy sync fails quietly and the command says how to get a cache.
func TestRecipesList_NoCache(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	serveRecipesDaemon(t, failing.URL+"/releases")
	stdout, _, err := runRootCmd(t, "recipes", "list")
	require.EqualError(t, err, "no cached recipes — run `devm recipes sync`")
	assert.Empty(t, stdout)
}

// The recipes commands need the daemon: with none listening they fail
// saying so.
func TestRecipesList_DaemonDown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sapi-recipes-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	err = identity.Prod.EnsureRuntimeDir()
	require.NoError(t, err)
	t.Setenv("DEVM_RECIPES_URL", noReleasesURL(t))

	stdout, _, err := runRootCmd(t, "recipes", "list")
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, "the devm daemon is not running (nothing answers on "+identity.Prod.SocketPath()+"); start it with `devm service start`", err.Error())
	assert.Empty(t, stdout)
}

func TestRecipesSearch_Hits(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "search", "python")
	require.NoError(t, err)
	assert.Equal(t, "lang/uv                        Python via uv\n", stdout)
}

func TestRecipesSearch_Limit(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "search", "--limit", "1", "lang")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(stdout, "\n"), stdout)
}

// get prints the body with its trailing newlines collapsed to one.
func TestRecipesGet_Body(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "get", "lang/go")
	require.NoError(t, err)
	assert.Equal(t, "# Go\n\nInstall go.\n", stdout)

	stdout, _, err = runRootCmd(t, "recipes", "get", "db/postgres")
	require.NoError(t, err)
	assert.Equal(t, "# Postgres\n", stdout)
}

func TestRecipesGet_Unknown(t *testing.T) {
	listFixture(t)
	stdout, _, err := runRootCmd(t, "recipes", "get", "lang/nope")
	require.EqualError(t, err, "recipe not found: lang/nope")
	assert.Empty(t, stdout)
}

func TestRecipesAssetLs_HappyPathSortedTabSeparated(t *testing.T) {
	buildAssetFixture(t, map[string]map[string][]byte{
		"tool/foo": {
			"z/last.md":   []byte("zzz"),
			"a/first.md":  []byte("a"),
			"m/middle.md": []byte("mm"),
		},
	})

	stdout, _, err := runRootCmd(t, "recipes", "asset", "ls", "tool/foo")
	require.NoError(t, err)
	assert.Equal(t, "1\t0644\ta/first.md\n2\t0644\tm/middle.md\n3\t0644\tz/last.md\n", stdout)
}

func TestRecipesAssetLs_UnknownRecipe_Errors(t *testing.T) {
	buildAssetFixture(t, nil)

	stdout, _, err := runRootCmd(t, "recipes", "asset", "ls", "tool/nope")
	require.EqualError(t, err, "recipe not found: tool/nope")
	assert.Empty(t, stdout)
}

func TestRecipesAssetLs_EmptyAssets_Succeeds(t *testing.T) {
	buildAssetFixture(t, map[string]map[string][]byte{
		"tool/foo": {},
	})

	stdout, _, err := runRootCmd(t, "recipes", "asset", "ls", "tool/foo")
	require.NoError(t, err)
	assert.Empty(t, stdout, "recipe with no assets emits no lines")
}

func TestRecipesAssetGet_HappyPath_RawBytes(t *testing.T) {
	body := []byte("skill body with\x00a NUL\xff\xfe and no trailing newline")
	buildAssetFixture(t, map[string]map[string][]byte{
		"tool/foo": {"skills/x.md": body},
	})

	stdout, _, err := runRootCmd(t, "recipes", "asset", "get", "tool/foo", "skills/x.md")
	require.NoError(t, err)
	assert.Equal(t, string(body), stdout, "stdout must be byte-identical to fixture")
}

func TestRecipesAssetGet_InvalidPath_Errors(t *testing.T) {
	buildAssetFixture(t, map[string]map[string][]byte{
		"tool/foo": {"skills/x.md": []byte("y")},
	})

	stdout, _, err := runRootCmd(t, "recipes", "asset", "get", "tool/foo", "../etc/passwd")
	require.EqualError(t, err, `invalid asset path: unsafe segment in "../etc/passwd"`)
	assert.Empty(t, stdout)
}

func TestRecipesAssetGet_UnknownAsset_Errors(t *testing.T) {
	buildAssetFixture(t, map[string]map[string][]byte{
		"tool/foo": {"skills/x.md": []byte("y")},
	})

	stdout, _, err := runRootCmd(t, "recipes", "asset", "get", "tool/foo", "skills/other.md")
	require.EqualError(t, err, "asset not found: skills/other.md in tool/foo")
	assert.Empty(t, stdout)
}

func TestRecipesStatus_Cached(t *testing.T) {
	dir := buildRecipesCache(t, nil)
	stdout, _, err := runRootCmd(t, "recipes", "status")
	require.NoError(t, err)
	assert.Equal(t, "cache dir:    "+dir+"\nlocal cache:  recipes-v2.0.0\n", stdout)
}

func TestRecipesStatus_NoCache(t *testing.T) {
	dir := serveRecipesDaemon(t, noReleasesURL(t))
	stdout, _, err := runRootCmd(t, "recipes", "status")
	require.NoError(t, err)
	assert.Equal(t, "cache dir:    "+dir+"\nlocal cache:  (none — run `devm recipes sync`)\n", stdout)
}

// A cache that cannot be read is an error saying why and how to
// replace it, not "none".
func TestRecipesStatus_CorruptCache(t *testing.T) {
	dir := buildRecipesCache(t, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "recipes.db"), []byte("not a database, long enough to be read as a header"), 0o644))
	stdout, _, err := runRootCmd(t, "recipes", "status")
	require.Error(t, err)
	assert.Equal(t, "cache dir:    "+dir+"\n", stdout)
	assert.Contains(t, err.Error(), "the recipes cache cannot be read: recipes: db at "+filepath.Join(dir, "recipes.db")+" is missing meta: file is not a database")
	assert.True(t, strings.HasSuffix(err.Error(), "; run `devm recipes sync` to replace it"), err.Error())
}

// sync downloads a release the cache does not hold, and says it is up
// to date when it does.
func TestRecipesSync_DownloadsThenUpToDate(t *testing.T) {
	src := filepath.Join(t.TempDir(), "recipes.db")
	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	require.NoError(t, recipes.InitSchema(context.Background(), db))
	_, err = db.ExecContext(context.Background(), `INSERT INTO meta VALUES ('version', 'recipes-v3.0.0')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	dir := serveRecipesDaemon(t, releasesServer(t, "recipes-v3.0.0", src))

	stdout, _, err := runRootCmd(t, "recipes", "sync")
	require.NoError(t, err)
	assert.Equal(t, "synced recipes-v3.0.0\n", stdout)
	assert.FileExists(t, filepath.Join(dir, "recipes.db"))

	stdout, _, err = runRootCmd(t, "recipes", "sync")
	require.NoError(t, err)
	assert.Equal(t, "already up to date (recipes-v3.0.0)\n", stdout)
}

// The recipes cache is the host's: the CLI reads and syncs it only
// through the daemon, so no file of the CLI imports the recipes
// package. (Its tests do, to build fixture databases.)
func TestRecipesCLI_NoRecipesImport(t *testing.T) {
	const pkg = "github.com/mdubb86/devm/internal/recipes"
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		f, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
		require.NoError(t, err)
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			require.NoError(t, err)
			assert.NotEqual(t, pkg, path, "%s imports %s", file, pkg)
		}
	}
}
