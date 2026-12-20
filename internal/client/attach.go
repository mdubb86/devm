package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// AttachProject asks the daemon whether project can be attached to, and
// answers where ssh finds it. A refusal is a *HostRefusal carrying the
// text to show.
func (c *Client) AttachProject(ctx context.Context, project string) (*wire.AttachTarget, error) {
	target := &wire.AttachTarget{}
	if err := c.postProtoJSON(ctx, "/project/attach", &hostv1.AttachProjectRequest{Project: project}, target); err != nil {
		return nil, err
	}
	return target, nil
}
