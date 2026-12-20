package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// PurgePlan lists every project directory on the host, sorted: each one
// to purge, with its size, or kept, with the reason.
func (c *Client) PurgePlan(ctx context.Context) ([]*hostv1.PurgeItem, error) {
	resp := &hostv1.PurgePlanResponse{}
	if err := c.postProto(ctx, "/purge/plan", &hostv1.PurgePlanRequest{}, resp); err != nil {
		return nil, err
	}
	return resp.GetItems(), nil
}

// Purge deletes the directories of projects and returns them. When one
// may no longer be purged nothing is deleted, and the refusal is a
// *HostRefusal carrying the text to show.
func (c *Client) Purge(ctx context.Context, projects []string) ([]string, error) {
	resp := &hostv1.PurgeResponse{}
	if err := c.postProto(ctx, "/purge", &hostv1.PurgeRequest{Projects: projects}, resp); err != nil {
		return nil, err
	}
	return resp.GetPurged(), nil
}
