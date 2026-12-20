package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// RecipesList is the host's cached recipes by name, in category when it
// is set. With no cache to read it is a *HostRefusal saying how to get
// one.
func (c *Client) RecipesList(ctx context.Context, category *string) ([]*hostv1.Recipe, error) {
	resp := &hostv1.RecipesListResponse{}
	if err := c.postProto(ctx, "/recipes/list", &hostv1.RecipesListRequest{Category: category}, resp); err != nil {
		return nil, err
	}
	return resp.GetRecipes(), nil
}

// RecipesSearch is up to limit of the host's cached recipes matching
// term, best first.
func (c *Client) RecipesSearch(ctx context.Context, term string, limit *int64) ([]*hostv1.Recipe, error) {
	resp := &hostv1.RecipesSearchResponse{}
	if err := c.postProto(ctx, "/recipes/search", &hostv1.RecipesSearchRequest{Term: term, Limit: limit}, resp); err != nil {
		return nil, err
	}
	return resp.GetRecipes(), nil
}

// RecipesGet is the markdown body of the host's cached recipe name; a
// recipe it does not hold is a *HostNotFound.
func (c *Client) RecipesGet(ctx context.Context, name string) (string, error) {
	resp := &hostv1.RecipesGetResponse{}
	if err := c.postProto(ctx, "/recipes/get", &hostv1.RecipesGetRequest{Name: name}, resp); err != nil {
		return "", err
	}
	return resp.GetContent(), nil
}

// RecipesAssetList is the assets of the host's cached recipe name, by
// path.
func (c *Client) RecipesAssetList(ctx context.Context, name string) ([]*hostv1.RecipeAsset, error) {
	resp := &hostv1.RecipesAssetListResponse{}
	if err := c.postProto(ctx, "/recipes/asset/ls", &hostv1.RecipesAssetListRequest{Name: name}, resp); err != nil {
		return nil, err
	}
	return resp.GetAssets(), nil
}

// RecipesAssetGet is the bytes of the asset at path in the host's
// cached recipe name.
func (c *Client) RecipesAssetGet(ctx context.Context, name, path string) ([]byte, error) {
	resp := &hostv1.RecipesAssetGetResponse{}
	if err := c.postProto(ctx, "/recipes/asset/get", &hostv1.RecipesAssetGetRequest{Name: name, Path: path}, resp); err != nil {
		return nil, err
	}
	return resp.GetContent(), nil
}

// RecipesSync has the host fetch the latest recipes release, returning
// its version and whether it was downloaded.
func (c *Client) RecipesSync(ctx context.Context) (version string, downloaded bool, err error) {
	resp := &hostv1.RecipesSyncResponse{}
	if err := c.postProto(ctx, "/recipes/sync", &hostv1.RecipesSyncRequest{}, resp); err != nil {
		return "", false, err
	}
	return resp.GetVersion(), resp.GetDownloaded(), nil
}

// RecipesStatus is where the host's recipes cache is and what it holds.
func (c *Client) RecipesStatus(ctx context.Context) (*hostv1.RecipesStatusResponse, error) {
	resp := &hostv1.RecipesStatusResponse{}
	if err := c.postProto(ctx, "/recipes/status", &hostv1.RecipesStatusRequest{}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
