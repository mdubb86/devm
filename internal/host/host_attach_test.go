package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/supervisor"
)

// attachGuest answers every command with code, or err when set, and
// records each command's argv.
type attachGuest struct {
	code int
	err  error

	mu    sync.Mutex
	calls [][]string
}

func (g *attachGuest) Run(_ context.Context, _ string, c guestexec.Command) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, c.Argv)
	return g.code, g.err
}

func (g *attachGuest) argvs() [][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([][]string(nil), g.calls...)
}

// attachHost is a host whose attach reads project p's VM from a fake
// tart.
type attachHost struct {
	client hostv1.HostServiceClient
	reg    *StartStopRegistry
	guest  *attachGuest
	// hub is the host's watch hub, which publishes nothing: a test sets
	// its revision.
	hub *watchHub
}

// setRevision moves the host's watch revision to rev.
func (ah *attachHost) setRevision(rev uint64) {
	ah.hub.mu.Lock()
	defer ah.hub.mu.Unlock()
	ah.hub.rev = rev
}

// newAttachHost serves a host under a fresh HOME whose tart lists p in
// state ("running", "stopped", or "" for no VM), and whose guest
// answers with guest.
func newAttachHost(t *testing.T, state string, guest *attachGuest) *attachHost {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	require.NoError(t, identity.Prod.EnsureRuntimeDir())

	list := "[]"
	if state != "" {
		list = `[{"Name":"p","State":"` + state + `"}]`
	}
	bin := filepath.Join(dir, "tart-fake")
	script := "#!/bin/sh\ncase \"$1\" in\n  list) echo '" + list + "' ;;\n  ip) echo 192.0.2.1 ;;\n  *) exit 1 ;;\nesac\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	ops := NewProjectOps(identity.Prod, supervisor.New(), tr, 0, NewProjectLocks(), nil, nil, NewStateCache(), nil)

	reg := &StartStopRegistry{}
	hub := newTestHub()
	hc, closeHost, err := Dial(&hostService{
		reg:    reg,
		attach: &attacher{ops: ops, guest: guest},
		watch:  hub,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return &attachHost{client: hc, reg: reg, guest: guest, hub: hub}
}

// attach asks the host whether p can be attached to.
func (ah *attachHost) attach(t *testing.T, project string) (*hostv1.AttachProjectResponse, error) {
	t.Helper()
	return ah.client.AttachProject(t.Context(), &hostv1.AttachProjectRequest{Project: project})
}

// provision records p's baseline: a start finished provisioning it.
func provisionAttachProject(t *testing.T) {
	t.Helper()
	require.NoError(t, WriteStateSnapshot(identity.Prod, "p", StateSnapshot{Cfg: schema.Config{Project: schema.Project{Name: "p"}}}))
}

func TestAttachProject_RefusesWhileStarting(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{})
	provisionAttachProject(t)
	require.NoError(t, ah.reg.beginStart("p", func() {}, func() error { return nil }))
	t.Cleanup(func() { ah.reg.endStart("p") })

	_, err := ah.attach(t, "p")
	requireStatus(t, err, codes.FailedPrecondition, "a start is running for p; `devm status` shows it")
	assert.Empty(t, ah.guest.argvs())
}

// A running start is the refusal even while its VM is not yet
// provisioned: the start check comes before the VM's state.
func TestAttachProject_StartRefusalWinsOverNotProvisioned(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{})
	require.NoError(t, ah.reg.beginStart("p", func() {}, func() error { return nil }))
	t.Cleanup(func() { ah.reg.endStart("p") })

	_, err := ah.attach(t, "p")
	requireStatus(t, err, codes.FailedPrecondition, "a start is running for p; `devm status` shows it")
}

func TestAttachProject_RefusesStoppedVM(t *testing.T) {
	for name, tc := range map[string]struct {
		state       string
		provisioned bool
	}{
		"no VM":                {state: ""},
		"VM stopped":           {state: "stopped", provisioned: true},
		"never provisioned":    {state: "running"},
		"stopped, no baseline": {state: "stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			ah := newAttachHost(t, tc.state, &attachGuest{})
			if tc.provisioned {
				provisionAttachProject(t)
			}
			_, err := ah.attach(t, "p")
			requireStatus(t, err, codes.FailedPrecondition, notStartedText)
			assert.Empty(t, ah.guest.argvs())
		})
	}
}

func TestAttachProject_RefusesWhenTargetInactive(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{code: 3})
	provisionAttachProject(t)

	_, err := ah.attach(t, "p")
	requireStatus(t, err, codes.FailedPrecondition, notStartedText)
	assert.Equal(t, [][]string{{"systemctl", "is-active", "devm.target"}}, ah.guest.argvs())
}

// A guest that cannot be reached is a failure, never a refusal.
func TestAttachProject_UnreachableGuestFails(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{err: errors.New("guest agent gone")})
	provisionAttachProject(t)

	_, err := ah.attach(t, "p")
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err), err.Error())
	assert.Contains(t, status.Convert(err).Message(), "guest agent gone")
}

// A fully started project can be attached to; the answer carries the
// host's watch revision, which the attach is settled at.
func TestAttachProject_AnswersTheHostsRevision(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{})
	provisionAttachProject(t)
	ah.setRevision(10)

	resp, err := ah.attach(t, "p")
	require.NoError(t, err)
	assert.EqualValues(t, 10, resp.GetSettledRevision())
	assert.Equal(t, [][]string{{"systemctl", "is-active", "devm.target"}}, ah.guest.argvs())
}

// The host only answers whether a project can be attached to; the
// operator writes the ssh entry, so the host writes nothing in the
// runtime dir.
func TestHostAttach_DoesNotTouchSSHConfig(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{})
	provisionAttachProject(t)
	before, err := os.ReadDir(identity.Prod.RuntimeDir())
	require.NoError(t, err)

	_, err = ah.attach(t, "p")
	require.NoError(t, err)
	after, err := os.ReadDir(identity.Prod.RuntimeDir())
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestAttachProject_InvalidName(t *testing.T) {
	ah := newAttachHost(t, "running", &attachGuest{})
	_, err := ah.attach(t, "../p")
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), err.Error())
	assert.Empty(t, ah.guest.argvs())
}
