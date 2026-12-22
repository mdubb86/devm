package host

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// projectNameRoutes calls each host route that takes a project name from
// its request with project p, through c, keyed by the route's method
// name.
func projectNameRoutes(c hostv1.HostServiceClient) map[string]func(ctx context.Context, p string) error {
	return map[string]func(ctx context.Context, p string) error{
		"StartProject": func(ctx context.Context, p string) error {
			s, err := c.StartProject(ctx, &hostv1.StartProjectRequest{Project: p, MacCwd: "/w", ProjectIp: "10.0.0.2"})
			if err != nil {
				return err
			}
			_, err = s.Recv()
			return err
		},
		"CancelStart": func(ctx context.Context, p string) error {
			_, err := c.CancelStart(ctx, &hostv1.CancelStartRequest{Project: p})
			return err
		},
		"ResolveProject": func(ctx context.Context, p string) error {
			_, err := c.ResolveProject(ctx, &hostv1.ResolveProjectRequest{Project: p, MacCwd: "/w"})
			return err
		},
		"AttachProject": func(ctx context.Context, p string) error {
			_, err := c.AttachProject(ctx, &hostv1.AttachProjectRequest{Project: p})
			return err
		},
		"StopPreview": func(ctx context.Context, p string) error {
			_, err := c.StopPreview(ctx, &hostv1.StopPreviewRequest{Project: p})
			return err
		},
		"StopProject": func(ctx context.Context, p string) error {
			s, err := c.StopProject(ctx, &hostv1.StopProjectRequest{Project: p})
			if err != nil {
				return err
			}
			_, err = s.Recv()
			return err
		},
		"CancelStop": func(ctx context.Context, p string) error {
			_, err := c.CancelStop(ctx, &hostv1.CancelStopRequest{Project: p})
			return err
		},
		"ReconcileProject": func(ctx context.Context, p string) error {
			_, err := c.ReconcileProject(ctx, &hostv1.ReconcileProjectRequest{Project: p, MacCwd: "/w", ProjectIp: "10.0.0.2"})
			return err
		},
		"ProjectStatus": func(ctx context.Context, p string) error {
			_, err := c.ProjectStatus(ctx, &hostv1.ProjectStatusRequest{Project: p})
			return err
		},
		"SecretSet": func(ctx context.Context, p string) error {
			_, err := c.SecretSet(ctx, &hostv1.SecretSetRequest{Project: p, Name: "TOKEN"})
			return err
		},
		"SecretGet": func(ctx context.Context, p string) error {
			_, err := c.SecretGet(ctx, &hostv1.SecretGetRequest{Project: p, Name: "TOKEN"})
			return err
		},
		"SecretList": func(ctx context.Context, p string) error {
			_, err := c.SecretList(ctx, &hostv1.SecretListRequest{Project: p})
			return err
		},
		"SecretDelete": func(ctx context.Context, p string) error {
			_, err := c.SecretDelete(ctx, &hostv1.SecretDeleteRequest{Project: p, Name: "TOKEN"})
			return err
		},
		"VolumeList": func(ctx context.Context, p string) error {
			s, err := c.VolumeList(ctx, &hostv1.VolumeListRequest{Project: p})
			if err != nil {
				return err
			}
			_, err = s.Recv()
			return err
		},
		"VolumeRemove": func(ctx context.Context, p string) error {
			_, err := c.VolumeRemove(ctx, &hostv1.VolumeRemoveRequest{Project: p, MacCwd: "/w", Name: "old"})
			return err
		},
		"RunFunction": func(ctx context.Context, p string) error {
			s, err := c.RunFunction(ctx, &hostv1.RunFunctionRequest{Project: p, Function: "f", MacCwd: "/w"})
			if err != nil {
				return err
			}
			_, err = s.Recv()
			return err
		},
		"PassthroughOpen": func(ctx context.Context, p string) error {
			_, err := c.PassthroughOpen(ctx, &hostv1.PassthroughOpenRequest{Project: p})
			return err
		},
		"PassthroughPending": func(ctx context.Context, p string) error {
			_, err := c.PassthroughPending(ctx, &hostv1.PassthroughPendingRequest{Project: p})
			return err
		},
		"PassthroughApprove": func(ctx context.Context, p string) error {
			_, err := c.PassthroughApprove(ctx, &hostv1.PassthroughApproveRequest{Project: p})
			return err
		},
		"PassthroughDeny": func(ctx context.Context, p string) error {
			_, err := c.PassthroughDeny(ctx, &hostv1.PassthroughDenyRequest{Project: p})
			return err
		},
		"PassthroughClose": func(ctx context.Context, p string) error {
			_, err := c.PassthroughClose(ctx, &hostv1.PassthroughCloseRequest{Project: p})
			return err
		},
		"EgressStatus": func(ctx context.Context, p string) error {
			_, err := c.EgressStatus(ctx, &hostv1.EgressStatusRequest{Project: p})
			return err
		},
		"Denials": func(ctx context.Context, p string) error {
			_, err := c.Denials(ctx, &hostv1.DenialsRequest{Project: p})
			return err
		},
		"ApproveReview": func(ctx context.Context, p string) error {
			_, err := c.ApproveReview(ctx, &hostv1.ApproveReviewRequest{Project: p, MacCwd: "/w"})
			return err
		},
		"Approve": func(ctx context.Context, p string) error {
			_, err := c.Approve(ctx, &hostv1.ApproveRequest{Project: p, MacCwd: "/w"})
			return err
		},
		"Propose": func(ctx context.Context, p string) error {
			_, err := c.Propose(ctx, &hostv1.ProposeRequest{Project: p, MacCwd: "/w"})
			return err
		},
		"VMStatus": func(ctx context.Context, p string) error {
			_, err := c.VMStatus(ctx, &hostv1.VMStatusRequest{Project: p})
			return err
		},
		"SnapshotCreate": func(ctx context.Context, p string) error {
			_, err := c.SnapshotCreate(ctx, &hostv1.SnapshotCreateRequest{Project: p})
			return err
		},
		"SnapshotRestore": func(ctx context.Context, p string) error {
			_, err := c.SnapshotRestore(ctx, &hostv1.SnapshotRestoreRequest{Project: p})
			return err
		},
		"SnapshotList": func(ctx context.Context, p string) error {
			_, err := c.SnapshotList(ctx, &hostv1.SnapshotListRequest{Project: p})
			return err
		},
		"SnapshotPrune": func(ctx context.Context, p string) error {
			_, err := c.SnapshotPrune(ctx, &hostv1.SnapshotPruneRequest{Project: p})
			return err
		},
		"SnapshotShow": func(ctx context.Context, p string) error {
			_, err := c.SnapshotShow(ctx, &hostv1.SnapshotShowRequest{Project: p})
			return err
		},
		"SnapshotClear": func(ctx context.Context, p string) error {
			_, err := c.SnapshotClear(ctx, &hostv1.SnapshotClearRequest{Project: p})
			return err
		},
		"AdoptProjects": func(ctx context.Context, p string) error {
			_, err := c.AdoptProjects(ctx, &hostv1.AdoptProjectsRequest{Addresses: map[string]string{p: "10.0.0.2"}})
			return err
		},
		"SetProjectAddress": func(ctx context.Context, p string) error {
			_, err := c.SetProjectAddress(ctx, &hostv1.SetProjectAddressRequest{Project: p, ProjectIp: "10.0.0.2"})
			return err
		},
	}
}

// projectNameExempt are the routes whose request names projects but that
// TestEveryRouteRefusesAnInvalidProjectName does not cover, with why.
var projectNameExempt = map[string]string{
	"Purge": "its projects are directories devm finds on disk, checked by the on-disk rule (isProjectDirName)",
}

// Every host route that takes a project name from a request refuses one
// devm.yaml could not declare, before it does anything with it.
func TestEveryRouteRefusesAnInvalidProjectName(t *testing.T) {
	c, closeHost, err := Dial(&hostService{reg: &StartStopRegistry{}, watch: newTestHub()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })

	for route, call := range projectNameRoutes(c) {
		for _, name := range []string{"a,b", "../p", strings.Repeat("a", 64)} {
			t.Run(route+"/"+name[:min(len(name), 8)], func(t *testing.T) {
				err := call(t.Context(), name)
				st := status.Convert(err)
				assert.Equal(t, codes.InvalidArgument, st.Code(), "%v", err)
				assert.Contains(t, st.Message(), "invalid project name")
			})
		}
	}
}

// Every host method whose request carries a project name (a project or
// projects field, or an addresses map keyed by project) is in
// projectNameRoutes or projectNameExempt, so a new route cannot miss the
// name check's test.
func TestProjectNameRoutesCoverEveryMethodThatTakesAProject(t *testing.T) {
	svc := hostv1.File_devm_host_v1_host_proto.Services().ByName("HostService")
	require.NotNil(t, svc)
	covered := projectNameRoutes(nil)
	var names []string
	for _, m := range hostv1.HostService_ServiceDesc.Methods {
		names = append(names, m.MethodName)
	}
	for _, s := range hostv1.HostService_ServiceDesc.Streams {
		names = append(names, s.StreamName)
	}
	require.Len(t, names, svc.Methods().Len(), "the service descriptor and the grpc ServiceDesc disagree")
	for _, name := range names {
		m := svc.Methods().ByName(protoreflect.Name(name))
		require.NotNil(t, m, "method %s is not in the file descriptor", name)
		fields := m.Input().Fields()
		if fields.ByName("project") == nil && fields.ByName("projects") == nil && fields.ByName("addresses") == nil {
			continue
		}
		_, inTable := covered[name]
		_, exempt := projectNameExempt[name]
		assert.True(t, inTable || exempt, "%s takes a project name: add it to projectNameRoutes, or to projectNameExempt with why", name)
	}
}
