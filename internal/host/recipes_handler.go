// recipes_handler wires the guest-facing /recipes/* HTTP API on the
// per-project guest-API listener at 192.168.127.1:81. Handlers are thin:
// they parse query params, open a fresh Query on the cached recipes.db,
// dispatch to the recipes package, and translate its typed sentinels to
// HTTP status codes. Registered from serveGuestAPIListener.
package host

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/recipes"
)

// recipeListItem is the on-wire shape of one row from /recipes/list.
// Handler-local so the shared recipes.Recipe struct — used for SQL
// scans and for /recipes/get where content is loaded — stays free of
// HTTP concerns.
type recipeListItem struct {
	Name        string `json:"name"`
	Category    string `json:"category"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}

// assetListItem is the on-wire shape of one row from
// /recipes/asset/ls. Same reasoning as recipeListItem.
type assetListItem struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Mode uint32 `json:"mode"`
}

// registerRecipesRoutes wires the four /recipes/* endpoints onto mux.
// openQuery is called per-request to obtain a fresh Query on the
// daemon's cached recipes.db (or a fake in tests). The handler closes
// the returned Query before returning.
func registerRecipesRoutes(mux *http.ServeMux, openQuery func() (*recipes.Query, error)) {
	mux.HandleFunc("/recipes/list", func(w http.ResponseWriter, r *http.Request) {
		handleRecipesList(w, r, openQuery)
	})
	mux.HandleFunc("/recipes/get", func(w http.ResponseWriter, r *http.Request) {
		handleRecipesGet(w, r, openQuery)
	})
	mux.HandleFunc("/recipes/asset/ls", func(w http.ResponseWriter, r *http.Request) {
		handleRecipesAssetLs(w, r, openQuery)
	})
	mux.HandleFunc("/recipes/asset/get", func(w http.ResponseWriter, r *http.Request) {
		handleRecipesAssetGet(w, r, openQuery)
	})
}

func handleRecipesList(w http.ResponseWriter, r *http.Request, openQuery func() (*recipes.Query, error)) {
	if r.Method != http.MethodGet {
		http.Error(w, "recipes: GET only", http.StatusMethodNotAllowed)
		return
	}
	q, ok := openRecipesQuery(r.Context(), w, "recipes/list", openQuery)
	if !ok {
		return
	}
	defer q.Close()
	rows, err := q.List("")
	if err != nil {
		daemonlog.Errorf(r.Context(), "recipes/list: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	items := make([]recipeListItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, recipeListItem{
			Name:        r.Name,
			Category:    r.Category,
			DisplayName: r.DisplayName,
			Description: r.Description,
		})
	}
	writeJSON(w, items)
	daemonlog.Infof(r.Context(), "recipes/list: %d rows", len(items))
}

func handleRecipesGet(w http.ResponseWriter, r *http.Request, openQuery func() (*recipes.Query, error)) {
	if r.Method != http.MethodGet {
		http.Error(w, "recipes: GET only", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "recipes/get: missing ?name", http.StatusBadRequest)
		return
	}
	q, ok := openRecipesQuery(r.Context(), w, "recipes/get", openQuery)
	if !ok {
		return
	}
	defer q.Close()
	rec, err := q.Get(name)
	if errors.Is(err, recipes.ErrRecipeNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		daemonlog.Errorf(r.Context(), "recipes/get %s: %v", name, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(rec.Content))
	daemonlog.Infof(r.Context(), "recipes/get: %s (%d bytes)", name, len(rec.Content))
}

func handleRecipesAssetLs(w http.ResponseWriter, r *http.Request, openQuery func() (*recipes.Query, error)) {
	if r.Method != http.MethodGet {
		http.Error(w, "recipes: GET only", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "recipes/asset/ls: missing ?name", http.StatusBadRequest)
		return
	}
	q, ok := openRecipesQuery(r.Context(), w, "recipes/asset/ls", openQuery)
	if !ok {
		return
	}
	defer q.Close()
	rows, err := q.ListAssets(r.Context(), name)
	if errors.Is(err, recipes.ErrRecipeNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		daemonlog.Errorf(r.Context(), "recipes/asset/ls %s: %v", name, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	items := make([]assetListItem, 0, len(rows))
	for _, a := range rows {
		items = append(items, assetListItem{Path: a.Path, Size: a.Size, Mode: a.Mode})
	}
	writeJSON(w, items)
	daemonlog.Infof(r.Context(), "recipes/asset/ls: %s (%d entries)", name, len(items))
}

func handleRecipesAssetGet(w http.ResponseWriter, r *http.Request, openQuery func() (*recipes.Query, error)) {
	if r.Method != http.MethodGet {
		http.Error(w, "recipes: GET only", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	path := r.URL.Query().Get("path")
	if name == "" || path == "" {
		http.Error(w, "recipes/asset/get: missing ?name or ?path", http.StatusBadRequest)
		return
	}
	q, ok := openRecipesQuery(r.Context(), w, "recipes/asset/get", openQuery)
	if !ok {
		return
	}
	defer q.Close()
	body, err := q.GetAsset(r.Context(), name, path)
	switch {
	case errors.Is(err, recipes.ErrInvalidAssetPath):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, recipes.ErrRecipeNotFound), errors.Is(err, recipes.ErrAssetNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		daemonlog.Errorf(r.Context(), "recipes/asset/get %s/%s: %v", name, path, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentTypeForAsset(path))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	daemonlog.Infof(r.Context(), "recipes/asset/get: %s/%s (%d bytes)", name, path, len(body))
}

// openRecipesQuery opens the cache for route's handler. With no cache
// yet it answers 409 with how to get one: a state the user fixes, not a
// daemon failure. Any other failure is logged and answered 500. ok is
// false when it answered.
func openRecipesQuery(ctx context.Context, w http.ResponseWriter, route string, openQuery func() (*recipes.Query, error)) (q *recipes.Query, ok bool) {
	q, err := openQuery()
	switch {
	case errors.Is(err, errNoRecipesCache):
		http.Error(w, err.Error(), http.StatusConflict)
		return nil, false
	case err != nil:
		daemonlog.Errorf(ctx, "%s: open query: %v", route, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	return q, true
}

// contentTypeForAsset returns the HTTP Content-Type for an asset by
// extension. Everything unknown is application/octet-stream — safe for
// piping to a file.
func contentTypeForAsset(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".md":
		return "text/markdown; charset=utf-8"
	case ".json":
		return "application/json"
	case ".yaml", ".yml", ".sh", ".txt":
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}
