package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ResolveProject is the project a command run in the folder macCwd acts
// on, where the folder's devm.yaml names project. A refusal is a
// *HostRefusal carrying the folder check's text.
func (c *Client) ResolveProject(ctx context.Context, macCwd, project string) (string, error) {
	resp := &hostv1.ResolveProjectResponse{}
	if err := c.postProto(ctx, "/project/resolve", &hostv1.ResolveProjectRequest{MacCwd: macCwd, Project: project}, resp); err != nil {
		return "", err
	}
	return resp.GetProject(), nil
}
