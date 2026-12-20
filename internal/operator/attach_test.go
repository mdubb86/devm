package operator

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
	"github.com/mdubb86/devm/internal/wire"
)

// notStartedRefusal is the host's refusal of an attach to a project
// that is not fully started.
const notStartedRefusal = "not started — run `devm start`"

// attachTest is an operator serving the daemon's socket under a fresh
// HOME, whose host answers attaches as the test sets.
type attachTest struct {
	c    *client.Client
	host *fakeHost
	// view is the operator's view, which reads no host: a test puts in
	// the records it holds.
	view *operatorView
}

func newAttachTest(t *testing.T) *attachTest {
	t.Helper()
	// A unix socket path is limited to 104 bytes: t.TempDir is too long.
	dir, err := os.MkdirTemp("/tmp", "sapi-attach-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	require.NoError(t, identity.Prod.EnsureRuntimeDir())

	host, hc := newFakeHost(t)
	srv := NewServer(identity.Prod.SocketPath(), wire.Build{}, nil)
	srv.hostClient = hc
	srv.view = newOperatorView(identity.Prod.TLD)
	srv.sshConfig = newOperatorSSHConfig(identity.Prod, srv.view)
	ln, err := srv.Listen()
	require.NoError(t, err)
	srv.ServeForTest(t, ln)
	return &attachTest{c: client.New(identity.Prod), host: host, view: srv.view}
}

// ready has the host answer that p can be attached to, settled at its
// revision rev.
func (at *attachTest) ready(rev uint64) {
	at.host.onAttach(func(context.Context, *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
		return &hostv1.AttachProjectResponse{SettledRevision: rev}, nil
	})
}

// The view has no record of p yet (the host's stream is behind the
// attach): the attach still answers only once ssh_config holds p, next
// to the projects the view reports running.
func TestAttach_WritesSSHConfigBeforeAnswering(t *testing.T) {
	at := newAttachTest(t)
	at.ready(0)
	at.view.put(&hostv1.ProjectRecord{Project: "q", VmRunning: true, Revision: 1})
	require.NotContains(t, sshConfigText(t), "Host devm-p")

	target, err := at.c.AttachProject(context.Background(), "p")
	require.NoError(t, err)
	assert.Equal(t, sshconfig.Path(identity.Prod), target.SSHConfigPath)
	assert.Equal(t, "devm-p", target.HostAlias)
	assert.Equal(t, []string{"Host devm-p", "Host devm-q"}, sshConfigHosts(t))
	attaches := requestsTo[*hostv1.AttachProjectRequest](at.host, hostv1.HostService_AttachProject_FullMethodName)
	require.Len(t, attaches, 1)
	assert.Equal(t, "p", attaches[0].GetProject())
}

// The view is behind the attach: another project's record, below the
// attach's settled revision, rewrites ssh_config, and p's entry stays.
func TestAttach_EntryOutlivesALaggingStream(t *testing.T) {
	at := newAttachTest(t)
	at.ready(10)

	_, err := at.c.AttachProject(context.Background(), "p")
	require.NoError(t, err)
	at.view.put(&hostv1.ProjectRecord{Project: "q", VmRunning: true, Revision: 3})
	assert.Equal(t, []string{"Host devm-p", "Host devm-q"}, sshConfigHosts(t))
}

// Once the view reaches the attach's settled revision, it alone says
// whether p runs.
func TestAttach_EntryFollowsTheViewOnceSettled(t *testing.T) {
	at := newAttachTest(t)
	at.ready(10)

	_, err := at.c.AttachProject(context.Background(), "p")
	require.NoError(t, err)
	at.view.put(&hostv1.ProjectRecord{Project: "q", VmRunning: true, Revision: 9})
	require.Equal(t, []string{"Host devm-p", "Host devm-q"}, sshConfigHosts(t))

	at.view.put(&hostv1.ProjectRecord{Project: "p", Revision: 10})
	assert.Equal(t, []string{"Host devm-q"}, sshConfigHosts(t))
}

// The CLI reads the attach answer by the keys it has always had.
func TestAttach_AnswerKeys(t *testing.T) {
	at := newAttachTest(t)
	at.ready(0)

	resp, err := rawRequest(context.Background(), identity.Prod.SocketPath(), http.MethodPost, "/project/attach", []byte(`{"project":"p"}`))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"sshConfigPath":"`+sshconfig.Path(identity.Prod)+`","hostAlias":"devm-p"}`, string(body))
}

// The ssh entry failing to be written fails the attach with its cause.
func TestAttachProject_SSHEntryFailureFails(t *testing.T) {
	at := newAttachTest(t)
	at.ready(0)
	dir := identity.Prod.RuntimeDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	logged := captureDaemonErrors(t)

	_, err := at.c.AttachProject(context.Background(), "p")
	require.Error(t, err)
	assert.NotErrorAs(t, err, new(*client.HostRefusal))
	assert.Contains(t, err.Error(), "write the ssh entry of p")
	assert.Contains(t, err.Error(), "permission denied")
	assert.Contains(t, logged.String(), "write the ssh entry of p")
}

// The refusal reaches the CLI as the host's text, byte for byte, and
// no ssh entry is written for it.
func TestClientAttachProject_RefusalIsVerbatim(t *testing.T) {
	at := newAttachTest(t)
	at.host.onAttach(func(context.Context, *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
		return nil, status.Error(codes.FailedPrecondition, notStartedRefusal)
	})

	resp, err := rawRequest(context.Background(), identity.Prod.SocketPath(), http.MethodPost, "/project/attach", []byte(`{"project":"p"}`))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, notStartedRefusal, string(body))

	_, err = at.c.AttachProject(context.Background(), "p")
	assert.EqualError(t, err, notStartedRefusal)
	assert.NotContains(t, sshConfigText(t), "Host devm-p")
}

// The host failing an attach fails it, never as a refusal: the CLI
// gets the host's reason, the failure is logged, and no ssh entry is
// written.
func TestAttachProject_HostFailureFails(t *testing.T) {
	at := newAttachTest(t)
	at.host.onAttach(func(context.Context, *hostv1.AttachProjectRequest) (*hostv1.AttachProjectResponse, error) {
		return nil, status.Error(codes.Internal, "probe devm.target: guest agent gone")
	})
	logged := captureDaemonErrors(t)

	_, err := at.c.AttachProject(context.Background(), "p")
	require.Error(t, err)
	assert.NotErrorAs(t, err, new(*client.HostRefusal))
	assert.Contains(t, err.Error(), "guest agent gone")
	assert.Contains(t, logged.String(), "guest agent gone")
	assert.NotContains(t, sshConfigText(t), "Host devm-p")
}
