package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ApproveReview is the review of project's config files in macCwd. A
// refusal (the folder belongs to another project) is a *HostRefusal
// carrying the text to show.
func (c *Client) ApproveReview(ctx context.Context, project, macCwd string) (*hostv1.ApproveReviewResponse, error) {
	resp := &hostv1.ApproveReviewResponse{}
	if err := c.postProto(ctx, "/project/approve/review", &hostv1.ApproveReviewRequest{Project: project, MacCwd: macCwd}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// Approve records the approval of req's config files, as reviewed: a
// file changed since the review is a *HostRefusal carrying the text to
// show.
func (c *Client) Approve(ctx context.Context, req *hostv1.ApproveRequest) (*hostv1.ApproveResponse, error) {
	resp := &hostv1.ApproveResponse{}
	if err := c.postProto(ctx, "/project/approve", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}
