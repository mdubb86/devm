package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/recipes"
	"github.com/mdubb86/devm/internal/wire"
)

// errNoRecipesCache is a read of a cache that holds no recipes database.
var errNoRecipesCache = errors.New("no cached recipes — run `devm recipes sync`")

// recipesCache is the host's recipes cache: the recipes database under
// dir and the sync that refreshes it from the releases endpoint. The
// daemon keeps one, read by the host's recipes calls and every guest's
// /recipes/* routes.
type recipesCache struct {
	dir    string
	syncer recipesSyncer
	// syncing holds one token, taken by each sync for its whole run:
	// syncs share one download file. A channel rather than a
	// sync.Mutex so a waiting sync gives up when its caller does, and
	// so a test (synctest) can see a sync blocked on it.
	syncing chan struct{}
}

// recipesSyncer refreshes the cache (recipes.Syncer).
type recipesSyncer interface {
	Sync(ctx context.Context, lazy bool) (recipes.SyncResult, error)
}

func newRecipesCache(dir, releasesURL string) *recipesCache {
	return &recipesCache{dir: dir, syncer: recipes.NewSyncer(dir, releasesURL), syncing: make(chan struct{}, 1)}
}

// sync refreshes the cache (lazy: only when last checked over a day
// ago), once no other sync of it runs.
func (rc *recipesCache) sync(ctx context.Context, lazy bool) (recipes.SyncResult, error) {
	select {
	case rc.syncing <- struct{}{}:
	case <-ctx.Done():
		return recipes.SyncResult{}, ctx.Err()
	}
	defer func() { <-rc.syncing }()
	return rc.syncer.Sync(ctx, lazy)
}

// open opens the cached database, or errNoRecipesCache when there is
// none: opening a missing file would create an empty one.
func (rc *recipesCache) open() (*recipes.Query, error) {
	path := filepath.Join(rc.dir, "recipes.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, errNoRecipesCache
	} else if err != nil {
		return nil, fmt.Errorf("recipes: %w", err)
	}
	return recipes.Open(path)
}

// openFresh refreshes a cache last checked over a day ago, then opens
// it. A refresh that fails is logged, and the cache it has is read.
func (rc *recipesCache) openFresh(ctx context.Context) (*recipes.Query, error) {
	res, err := rc.sync(ctx, true)
	switch {
	case err != nil:
		daemonlog.Errorf(ctx, "recipes: refresh the cache: %v (reading the cache as it is)", err)
	case res.Downloaded:
		daemonlog.Infof(ctx, "recipes: refreshed the cache to %s", res.Version)
	}
	return rc.open()
}

// recipesError is err as the status a recipes call answers with.
func recipesError(err error) error {
	switch {
	case errors.Is(err, errNoRecipesCache):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, recipes.ErrRecipeNotFound), errors.Is(err, recipes.ErrAssetNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, recipes.ErrInvalidAssetPath), errors.Is(err, recipes.ErrInvalidSearch):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// withFreshRecipes runs read on the freshly opened cache, answering a
// failure as recipesError does.
func withFreshRecipes[Resp any](ctx context.Context, rc *recipesCache, read func(*recipes.Query) (Resp, error)) (Resp, error) {
	var zero Resp
	q, err := rc.openFresh(ctx)
	if err != nil {
		return zero, recipesError(err)
	}
	defer q.Close()
	resp, err := read(q)
	if err != nil {
		return zero, recipesError(err)
	}
	return resp, nil
}

func recipeMessages(rows []recipes.Recipe) []*hostv1.Recipe {
	out := make([]*hostv1.Recipe, 0, len(rows))
	for _, r := range rows {
		out = append(out, &hostv1.Recipe{
			Name: r.Name, Category: r.Category, DisplayName: r.DisplayName,
			Description: r.Description, Keywords: r.Keywords, Since: r.Since,
		})
	}
	return out
}

// RecipesList lists the cached recipes by name, in one category when
// the request names one.
func (s *hostService) RecipesList(ctx context.Context, req *hostv1.RecipesListRequest) (*hostv1.RecipesListResponse, error) {
	return withFreshRecipes(ctx, s.recipes, func(q *recipes.Query) (*hostv1.RecipesListResponse, error) {
		rows, err := q.List(req.GetCategory())
		if err != nil {
			return nil, err
		}
		return &hostv1.RecipesListResponse{Recipes: recipeMessages(rows)}, nil
	})
}

// RecipesSearch full-text searches the cached recipes, best match first.
func (s *hostService) RecipesSearch(ctx context.Context, req *hostv1.RecipesSearchRequest) (*hostv1.RecipesSearchResponse, error) {
	limit := wire.DefaultRecipesSearchLimit
	if req.Limit != nil {
		limit = int(req.GetLimit())
	}
	if limit <= 0 {
		return nil, status.Errorf(codes.InvalidArgument, "recipes: search %q: the limit must be positive, not %d", req.GetTerm(), limit)
	}
	return withFreshRecipes(ctx, s.recipes, func(q *recipes.Query) (*hostv1.RecipesSearchResponse, error) {
		rows, err := q.Search(req.GetTerm(), limit)
		if err != nil {
			return nil, err
		}
		return &hostv1.RecipesSearchResponse{Recipes: recipeMessages(rows)}, nil
	})
}

// RecipesGet is a cached recipe's markdown body.
func (s *hostService) RecipesGet(ctx context.Context, req *hostv1.RecipesGetRequest) (*hostv1.RecipesGetResponse, error) {
	return withFreshRecipes(ctx, s.recipes, func(q *recipes.Query) (*hostv1.RecipesGetResponse, error) {
		r, err := q.Get(req.GetName())
		if err != nil {
			return nil, err
		}
		return &hostv1.RecipesGetResponse{Content: r.Content}, nil
	})
}

// RecipesAssetList lists a cached recipe's assets by path.
func (s *hostService) RecipesAssetList(ctx context.Context, req *hostv1.RecipesAssetListRequest) (*hostv1.RecipesAssetListResponse, error) {
	return withFreshRecipes(ctx, s.recipes, func(q *recipes.Query) (*hostv1.RecipesAssetListResponse, error) {
		rows, err := q.ListAssets(ctx, req.GetName())
		if err != nil {
			return nil, err
		}
		assets := make([]*hostv1.RecipeAsset, 0, len(rows))
		for _, a := range rows {
			assets = append(assets, &hostv1.RecipeAsset{Path: a.Path, Size: a.Size, Mode: a.Mode})
		}
		return &hostv1.RecipesAssetListResponse{Assets: assets}, nil
	})
}

// RecipesAssetGet is one cached asset's bytes.
func (s *hostService) RecipesAssetGet(ctx context.Context, req *hostv1.RecipesAssetGetRequest) (*hostv1.RecipesAssetGetResponse, error) {
	return withFreshRecipes(ctx, s.recipes, func(q *recipes.Query) (*hostv1.RecipesAssetGetResponse, error) {
		body, err := q.GetAsset(ctx, req.GetName(), req.GetPath())
		if err != nil {
			return nil, err
		}
		return &hostv1.RecipesAssetGetResponse{Content: body}, nil
	})
}

// RecipesSync fetches the latest release into the cache, whatever its
// age.
func (s *hostService) RecipesSync(ctx context.Context, _ *hostv1.RecipesSyncRequest) (*hostv1.RecipesSyncResponse, error) {
	res, err := s.recipes.sync(ctx, false)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if res.Downloaded {
		daemonlog.Infof(ctx, "recipes: synced the cache to %s", res.Version)
	}
	return &hostv1.RecipesSyncResponse{Version: res.Version, Downloaded: res.Downloaded}, nil
}

// RecipesStatus reports where the cache is and the version it holds,
// or why its database cannot be read.
func (s *hostService) RecipesStatus(ctx context.Context, _ *hostv1.RecipesStatusRequest) (*hostv1.RecipesStatusResponse, error) {
	resp := &hostv1.RecipesStatusResponse{CacheDir: s.recipes.dir}
	q, err := s.recipes.open()
	if errors.Is(err, errNoRecipesCache) {
		return resp, nil
	}
	resp.Cached = true
	if err != nil {
		daemonlog.Errorf(ctx, "recipes: status: open the cache: %v", err)
		resp.Error = proto.String(err.Error())
		return resp, nil
	}
	defer q.Close()
	v, err := q.Version()
	if err != nil {
		daemonlog.Errorf(ctx, "recipes: status: read the cache's version: %v", err)
		resp.Error = proto.String("read its version: " + err.Error())
		return resp, nil
	}
	resp.Version = proto.String(v)
	return resp, nil
}
