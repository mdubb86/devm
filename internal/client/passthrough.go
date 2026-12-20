package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// PassthroughOpen opens project's passthrough window for
// durationSeconds, which must be positive: there is no default.
func (c *Client) PassthroughOpen(ctx context.Context, project string, durationSeconds int32) (*hostv1.PassthroughOpenResponse, error) {
	resp := &hostv1.PassthroughOpenResponse{}
	if err := c.postProto(ctx, "/project/passthrough/open", &hostv1.PassthroughOpenRequest{Project: project, DurationSeconds: durationSeconds}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PassthroughPending is project's pending guest request. None is a
// *HostRefusal.
func (c *Client) PassthroughPending(ctx context.Context, project string) (*hostv1.PassthroughPendingResponse, error) {
	resp := &hostv1.PassthroughPendingResponse{}
	if err := c.postProto(ctx, "/project/passthrough/pending", &hostv1.PassthroughPendingRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PassthroughApprove opens the window for project's pending request
// requestID, as PassthroughPending answered it. A request the guest
// replaced since is a *HostRefusal.
func (c *Client) PassthroughApprove(ctx context.Context, project, requestID string) (*hostv1.PassthroughApproveResponse, error) {
	resp := &hostv1.PassthroughApproveResponse{}
	if err := c.postProto(ctx, "/project/passthrough/approve", &hostv1.PassthroughApproveRequest{Project: project, RequestId: requestID}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PassthroughDeny clears project's pending request. None is a
// *HostRefusal.
func (c *Client) PassthroughDeny(ctx context.Context, project string) (*hostv1.PassthroughDenyResponse, error) {
	resp := &hostv1.PassthroughDenyResponse{}
	if err := c.postProto(ctx, "/project/passthrough/deny", &hostv1.PassthroughDenyRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// PassthroughClose closes project's passthrough window; with none open
// it answers was_open false.
func (c *Client) PassthroughClose(ctx context.Context, project string) (*hostv1.PassthroughCloseResponse, error) {
	resp := &hostv1.PassthroughCloseResponse{}
	if err := c.postProto(ctx, "/project/passthrough/close", &hostv1.PassthroughCloseRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// EgressStatus is project's egress policy, and its window's expiry while
// one is open.
func (c *Client) EgressStatus(ctx context.Context, project string) (*hostv1.EgressStatusResponse, error) {
	resp := &hostv1.EgressStatusResponse{}
	if err := c.postProto(ctx, "/project/egress-status", &hostv1.EgressStatusRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// Denials is the requests project's allow-list rejected, most rejected
// first.
func (c *Client) Denials(ctx context.Context, project string) (*hostv1.DenialsResponse, error) {
	resp := &hostv1.DenialsResponse{}
	if err := c.postProto(ctx, "/project/denials", &hostv1.DenialsRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
