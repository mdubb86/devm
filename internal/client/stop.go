package client

import (
	"context"
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// stopMayStillRun ends the error of a stop whose events stopped early:
// only CancelStop stops it, so it may be running on.
const stopMayStillRun = "it may still be running on the host; `devm status` shows the VM's state"

// StopPreview asks the daemon what a stop or teardown of req.Project
// would do: whether its VM exists, the snapshots it would take, and the
// refusal it would meet.
func (c *Client) StopPreview(ctx context.Context, req *hostv1.StopPreviewRequest) (*hostv1.StopPreviewResponse, error) {
	resp := &hostv1.StopPreviewResponse{}
	if err := c.postProto(ctx, "/project/stop/preview", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// StopProject runs a stop or teardown of req.Project in the daemon,
// calling onEvent with each of its events as it arrives, and returns its
// result. A refusal is a result (STOP_STATE_REFUSED), not an error.
func (c *Client) StopProject(ctx context.Context, req *hostv1.StopProjectRequest, onEvent func(*hostv1.StopEvent)) (*hostv1.StopResult, error) {
	var res *hostv1.StopResult
	err := postProtoStream(ctx, c, "/project/stop", req, func() *hostv1.StopEvent { return &hostv1.StopEvent{} }, func(ev *hostv1.StopEvent) (bool, error) {
		onEvent(ev)
		res = ev.GetResult()
		return res != nil, nil
	})
	var ended *streamEndedError
	if errors.As(err, &ended) {
		return nil, fmt.Errorf("%w; %s", err, stopMayStillRun)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// CancelStop asks project's running stop or teardown to end at its next
// step boundary. The daemon answers at once; the stop's own stream
// carries the INTERRUPTED result. It returns *HostNotFound when no stop
// of project is running.
func (c *Client) CancelStop(ctx context.Context, project string) error {
	return c.postCancel(ctx, "/project/stop/cancel", project)
}
