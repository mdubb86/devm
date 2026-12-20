package operator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// An exhausted pool fails the reconcile before the host does anything,
// with the text and status it answered before the operator allocated.
func TestReconcile_ExhaustedPoolFailsBeforeHostWork(t *testing.T) {
	stub := &relayStub{}
	_, c := serveRelayStub(t, stub)
	probeIPInUse = func(identity.Config, string) (bool, error) { return true, nil }
	errs := captureDaemonErrors(t)

	_, err := c.ReconcileProject(context.Background(), &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: "/w"})
	require.Error(t, err)
	// Word for word what the host's own allocation failure answered
	// (Internal, relayed as a 500 with its text) before the operator
	// allocated.
	assert.Equal(t, "project/reconcile: status 500: apply iron-proxy: allocate project ip: "+allSquattedExhaustion(), err.Error())
	assert.Empty(t, stub.requests(), "the host was not asked to reconcile")
	assert.NotContains(t, errs.String(), "allocate project ip", "a full pool is a refusal, not a daemon failure")
}

// A name a session selector cannot carry is refused by the operator,
// as the host refuses it, before the host is asked or an address is
// allocated.
func TestReconcile_BadNameIsRefusedBeforeTheHost(t *testing.T) {
	stub := &relayStub{}
	_, c := serveRelayStub(t, stub)

	_, err := c.ReconcileProject(context.Background(), &hostv1.ReconcileProjectRequest{Project: "p,devm-entity=app", MacCwd: "/w"})
	var invalid *client.HostInvalidArgument
	require.ErrorAs(t, err, &invalid)
	assert.Empty(t, stub.requests(), "the host was not asked to reconcile")
}

// With the daemon down the client says so, as for every command.
func TestReconcileProject_DaemonDown(t *testing.T) {
	daemonDownHome(t)
	_, err := client.New(identity.Prod).ReconcileProject(context.Background(), &hostv1.ReconcileProjectRequest{Project: "p", MacCwd: "/w"})
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}
