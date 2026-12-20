package client

import (
	"context"
	"fmt"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ValidateProject validates the working copy of the config files in
// macCwd: the answer's errors say why they are not valid, and its
// services how many services they configure when they are.
func (c *Client) ValidateProject(ctx context.Context, macCwd string) (*hostv1.ValidateProjectResponse, error) {
	resp := &hostv1.ValidateProjectResponse{}
	if err := c.postProto(ctx, "/project/validate", &hostv1.ValidateProjectRequest{MacCwd: macCwd}, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// RunFunction is what runs req's function on the Mac. While another
// command holds the project, waiting is called with what that is. A
// refusal (a working copy that differs from the approval) is a
// *HostRefusal and a function no approved script defines a
// *HostNotFound, each carrying the text to show.
func (c *Client) RunFunction(ctx context.Context, req *hostv1.RunFunctionRequest, waiting func(text string)) (*hostv1.RunFunctionResponse, error) {
	var resp *hostv1.RunFunctionResponse
	err := postProtoStream(ctx, c, "/project/run", req,
		func() *hostv1.RunFunctionEvent { return &hostv1.RunFunctionEvent{} },
		func(ev *hostv1.RunFunctionEvent) (bool, error) {
			switch e := ev.GetEvent().(type) {
			case *hostv1.RunFunctionEvent_Waiting:
				waiting(e.Waiting.GetText())
				return false, nil
			case *hostv1.RunFunctionEvent_Result:
				resp = e.Result
				return true, nil
			default:
				return false, fmt.Errorf("project/run: an event of unknown kind %T", e)
			}
		})
	return resp, err
}
