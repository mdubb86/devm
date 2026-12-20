package client

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// Propose records a proposal of project's config files in macCwd, on
// branch, for review with `devm approve`, and returns the host's answer
// to show: what it recorded, or that nothing changed. An empty branch
// or reason is none. A refusal is *HostRefusal.
func (c *Client) Propose(ctx context.Context, project, macCwd, branch, reason string) (string, error) {
	req := &hostv1.ProposeRequest{Project: project, MacCwd: macCwd}
	if branch != "" {
		req.Branch = proto.String(branch)
	}
	if reason != "" {
		req.Reason = proto.String(reason)
	}
	resp := &hostv1.ProposeResponse{}
	if err := c.postProto(ctx, "/project/propose", req, resp); err != nil {
		return "", err
	}
	return resp.GetMessage(), nil
}

// VMStatus is the project's VM as the host reports it.
func (c *Client) VMStatus(ctx context.Context, project string) (*hostv1.VMStatusResponse, error) {
	resp := &hostv1.VMStatusResponse{}
	if err := c.postProto(ctx, "/project/vm-status", &hostv1.VMStatusRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
