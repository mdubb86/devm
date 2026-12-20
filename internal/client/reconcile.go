package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ReconcileProject asks the daemon to reconcile req's project. A
// refusal is a *HostRefusal carrying the text to show.
func (c *Client) ReconcileProject(ctx context.Context, req *hostv1.ReconcileProjectRequest) (*hostv1.ReconcileProjectResponse, error) {
	resp := &hostv1.ReconcileProjectResponse{}
	if err := c.postProto(ctx, "/project/reconcile", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
