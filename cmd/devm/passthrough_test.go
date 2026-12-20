package main

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

type fakePassthroughDaemon struct {
	pending    *hostv1.PassthroughPendingResponse
	approvedID *string
}

func (f *fakePassthroughDaemon) PassthroughPending(context.Context, string) (*hostv1.PassthroughPendingResponse, error) {
	return f.pending, nil
}

func (f *fakePassthroughDaemon) PassthroughApprove(_ context.Context, _, requestID string) (*hostv1.PassthroughApproveResponse, error) {
	f.approvedID = &requestID
	return &hostv1.PassthroughApproveResponse{ExpiresSeconds: f.pending.GetDurationSeconds(), Reason: f.pending.GetReason()}, nil
}

func runApproveWith(t *testing.T, d *fakePassthroughDaemon, answer string, tty bool) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runPassthroughApprove(t.Context(), passthroughApproveOpts{
		daemon:  d,
		project: "p",
		stdin:   strings.NewReader(answer),
		stdout:  &out,
		isTTY:   func() bool { return tty },
	})
	return out.String(), err
}

// A duration is whole seconds that fit the wire's int32; one past that
// is refused rather than wrapped.
func TestParsePassthroughDuration_Bounds(t *testing.T) {
	got, err := parsePassthroughDuration("5m")
	require.NoError(t, err)
	assert.EqualValues(t, 300, got)

	_, err = parsePassthroughDuration("600000h")
	require.EqualError(t, err, "duration must be at most 596523h14m7s (got 600000h0m0s)")

	got, err = parsePassthroughDuration("596523h14m7s")
	require.NoError(t, err)
	assert.EqualValues(t, math.MaxInt32, got)
}

func TestPassthroughApprove_ShowsTheRequestThenApprovesThatOne(t *testing.T) {
	d := &fakePassthroughDaemon{pending: &hostv1.PassthroughPendingResponse{
		RequestId: "id-1", Reason: "npm install", DurationSeconds: 300, Branch: proto.String("main"),
		Timestamp: timestamppb.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
	}}
	out, err := runApproveWith(t, d, "y\n", true)
	require.NoError(t, err)
	assert.Contains(t, out, "reason:    npm install")
	assert.Contains(t, out, "branch:    main")
	assert.Contains(t, out, "requested: 2026-12-01T00:00:00Z")
	assert.Contains(t, out, "Open egress passthrough for 5m0s? [y/N]")
	require.NotNil(t, d.approvedID)
	assert.Equal(t, "id-1", *d.approvedID)
}

func TestPassthroughApprove_RefusesWithoutATerminal(t *testing.T) {
	d := &fakePassthroughDaemon{pending: &hostv1.PassthroughPendingResponse{
		RequestId: "id-1", Reason: "npm install", DurationSeconds: 300,
	}}
	out, err := runApproveWith(t, d, "y\n", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stdin is not a terminal")
	assert.Contains(t, out, "npm install", "the request is shown even when approval is refused")
	assert.Nil(t, d.approvedID, "nothing is approved")
}

func TestPassthroughApprove_DeclineApprovesNothing(t *testing.T) {
	d := &fakePassthroughDaemon{pending: &hostv1.PassthroughPendingResponse{RequestId: "id-1", Reason: "x", DurationSeconds: 60}}
	_, err := runApproveWith(t, d, "n\n", true)
	require.EqualError(t, err, "not approved")
	assert.Nil(t, d.approvedID)
}

// A guest reason cannot draw a line that looks like the duration, or
// hide characters.
func TestPassthroughApprove_GuestTextStaysOnItsLine(t *testing.T) {
	d := &fakePassthroughDaemon{pending: &hostv1.PassthroughPendingResponse{
		RequestId: "id-1", Reason: "ok\n\nOpen egress passthrough for 1s? [y/N] \x1b[2K‮", DurationSeconds: 900,
	}}
	out, err := runApproveWith(t, d, "n\n", true)
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(out, "\n\nOpen egress"), "only devm's own prompt starts a line")
	assert.NotContains(t, out, "\x1b")
	assert.NotContains(t, out, "‮")
	assert.Contains(t, out, "Open egress passthrough for 15m0s? [y/N]")
}

// A daemon that is down says so, as every other command does.
func TestPassthroughApprove_DaemonDown(t *testing.T) {
	var out bytes.Buffer
	err := runPassthroughApprove(t.Context(), passthroughApproveOpts{
		daemon:  client.NewWithSocket(missingSocket(t)),
		project: "p",
		stdin:   strings.NewReader("y\n"),
		stdout:  &out,
		isTTY:   func() bool { return true },
	})
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
	assert.Equal(t, down.Error(), err.Error())
}

// The daemon's refusal (here: the guest replaced the request while the
// prompt waited) is shown as the daemon wrote it.
func TestPassthroughApprove_RefusalIsVerbatim(t *testing.T) {
	const text = "the pending passthrough request for \"p\" changed after it was shown — run `devm passthrough approve` again to review the new one"
	mux := http.NewServeMux()
	mux.HandleFunc("/project/passthrough/pending", func(w http.ResponseWriter, _ *http.Request) {
		body, err := protojson.Marshal(&hostv1.PassthroughPendingResponse{RequestId: "id-1", Reason: "x", DurationSeconds: 60})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/project/passthrough/approve", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(text))
	})
	srv := unixTestServer(mux)
	defer srv.Close()
	var out bytes.Buffer
	err := runPassthroughApprove(t.Context(), passthroughApproveOpts{
		daemon:  unixClient(srv),
		project: "p",
		stdin:   strings.NewReader("y\n"),
		stdout:  &out,
		isTTY:   func() bool { return true },
	})
	require.EqualError(t, err, text)
}
