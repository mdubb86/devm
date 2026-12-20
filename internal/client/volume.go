package client

import (
	"context"
	"fmt"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// VolumeList is project's repos and volumes, repos first, as the
// approved config at macCwd declares them. While another command holds
// the project, waiting is called with what that is. A refusal (a
// working copy that differs from the approval, a folder bound to
// another project) is a *HostRefusal carrying the text to show.
func (c *Client) VolumeList(ctx context.Context, project, macCwd string, waiting func(text string)) ([]*hostv1.Volume, error) {
	var volumes []*hostv1.Volume
	err := postProtoStream(ctx, c, "/project/volumes", &hostv1.VolumeListRequest{Project: project, MacCwd: macCwd},
		func() *hostv1.VolumeListEvent { return &hostv1.VolumeListEvent{} },
		func(ev *hostv1.VolumeListEvent) (bool, error) {
			switch e := ev.GetEvent().(type) {
			case *hostv1.VolumeListEvent_Waiting:
				waiting(e.Waiting.GetText())
				return false, nil
			case *hostv1.VolumeListEvent_Result:
				volumes = e.Result.GetVolumes()
				return true, nil
			default:
				return false, fmt.Errorf("project/volumes: an event of unknown kind %T", e)
			}
		})
	return volumes, err
}
