package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/route"
)

// freshHost serves ServeTestHost's host from identity.Prod's state
// under a fresh HOME, and returns its client.
func freshHost(t *testing.T) hostv1.HostServiceClient {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	hc, _ := ServeTestHost(t, identity.Prod, NewStateCache(), route.New(identity.Prod.TLD))
	return hc
}

func TestResolveProject_Bound(t *testing.T) {
	hc := freshHost(t)
	folder := t.TempDir()
	require.NoError(t, BindFolder(identity.Prod, "real", folder, failOnFolderSkip(t)))

	got, err := hc.ResolveProject(t.Context(), &hostv1.ResolveProjectRequest{MacCwd: folder, Project: "real"})
	require.NoError(t, err)
	assert.Equal(t, "real", got.GetProject())

	_, err = hc.ResolveProject(t.Context(), &hostv1.ResolveProjectRequest{MacCwd: folder, Project: "guest"})
	requireStatus(t, err, codes.FailedPrecondition, (&FolderBoundError{Folder: folder, Bound: "real", Requested: "guest"}).Error())
}

func TestResolveProject_Released(t *testing.T) {
	hc := freshHost(t)
	folder := t.TempDir()
	require.NoError(t, BindFolder(identity.Prod, "old", folder, failOnFolderSkip(t)))
	require.NoError(t, ReleaseProjectFolders(identity.Prod, "old"))

	_, err := hc.ResolveProject(t.Context(), &hostv1.ResolveProjectRequest{MacCwd: folder, Project: "new"})
	requireStatus(t, err, codes.FailedPrecondition, (&FolderReleasedError{Folder: folder, Last: "old", Requested: "new"}).Error())
}

// A folder devm has never seen keeps the name its devm.yaml gives.
func TestResolveProject_Unseen(t *testing.T) {
	hc := freshHost(t)
	got, err := hc.ResolveProject(t.Context(), &hostv1.ResolveProjectRequest{MacCwd: t.TempDir(), Project: "fresh"})
	require.NoError(t, err)
	assert.Equal(t, "fresh", got.GetProject())
}

func TestResolveProject_RejectsABadRequest(t *testing.T) {
	hc := freshHost(t)
	for name, req := range map[string]*hostv1.ResolveProjectRequest{
		"no folder": {Project: "p"},
		"bad name":  {MacCwd: t.TempDir(), Project: "../p"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := hc.ResolveProject(t.Context(), req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
}
