package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// startMayStillRun ends the error of a start whose events stopped
// early: only a cancel stops a start, so it may be running on.
const startMayStillRun = "the start may still be running — `devm status` shows it, `devm stop` cancels it"

// StartProject starts req.Project in the daemon, calling onEvent with
// each of the start's events as it arrives, and returns the start's
// result. It returns *HostRefusal, saying why, when the host refuses the
// start: a start or a stop of the project is already running.
func (c *Client) StartProject(ctx context.Context, req *hostv1.StartProjectRequest, onEvent func(*hostv1.StartEvent)) (*hostv1.StartResult, error) {
	var res *hostv1.StartResult
	err := postProtoStream(ctx, c, "/project/start", req, func() *hostv1.StartEvent { return &hostv1.StartEvent{} }, func(ev *hostv1.StartEvent) (bool, error) {
		onEvent(ev)
		res = ev.GetResult()
		return res != nil, nil
	})
	var ended *streamEndedError
	if errors.As(err, &ended) {
		return nil, fmt.Errorf("%w; %s", err, startMayStillRun)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// CancelStart cancels project's running start. The daemon answers at
// once; the start ends on its own soon after. It returns *HostNotFound
// when no start of project is running.
func (c *Client) CancelStart(ctx context.Context, project string) error {
	return c.postCancel(ctx, "/project/start/cancel", project)
}

// ProjectsBusy names, sorted, the projects whose start and whose stop
// the daemon is running.
func (c *Client) ProjectsBusy(ctx context.Context) (*hostv1.ProjectsBusyResponse, error) {
	resp, err := c.do(ctx, http.MethodGet, "/project/busy")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := &hostv1.ProjectsBusyResponse{}
	if err := readProtoResponse(resp, "project/busy", out); err != nil {
		return nil, err
	}
	return out, nil
}
