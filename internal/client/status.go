package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ProjectStatus asks the daemon what the host knows of req's project.
func (c *Client) ProjectStatus(ctx context.Context, req *hostv1.ProjectStatusRequest) (*hostv1.ProjectStatusResponse, error) {
	resp := &hostv1.ProjectStatusResponse{}
	if err := c.postProto(ctx, "/project/status", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
