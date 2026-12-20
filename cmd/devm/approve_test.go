package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
)

// fakeApproveDaemon is a test server that answers the approve review
// with a canned review and records the approve calls.
type fakeApproveDaemon struct {
	*httptest.Server
	review      *hostv1.ApproveReviewResponse
	approveHits int
	approveReq  *hostv1.ApproveRequest
	// approvedConfigError is what approve says of the approved
	// devm.yaml.
	approvedConfigError *string
}

func newFakeApproveDaemon(t *testing.T, review *hostv1.ApproveReviewResponse) *fakeApproveDaemon {
	f := &fakeApproveDaemon{review: review}
	mux := http.NewServeMux()
	mux.HandleFunc("/project/approve/review", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, f.review)
	})
	mux.HandleFunc("/project/approve", func(w http.ResponseWriter, r *http.Request) {
		f.approveHits++
		f.approveReq = &hostv1.ApproveRequest{}
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = protojson.Unmarshal(body, f.approveReq)
		}
		assert.NoError(t, err, "fake daemon: project/approve")
		writeProto(t, w, &hostv1.ApproveResponse{ApprovedConfigError: f.approvedConfigError})
	})
	f.Server = unixTestServer(mux)
	return f
}

// writeProto answers msg as protojson, as the daemon answers a host
// call.
func writeProto(t *testing.T, w http.ResponseWriter, msg proto.Message) {
	body, err := protojson.Marshal(msg)
	assert.NoError(t, err, "fake daemon: encode the answer")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// unixTestServer serves h on a unix socket, as the daemon serves its
// API; client() reaches it.
func unixTestServer(h http.Handler) *httptest.Server {
	dir, err := os.MkdirTemp("/tmp", "approve-")
	if err != nil {
		panic(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	if err != nil {
		panic(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = ln
	srv.Start()
	return srv
}

// missingSocket is a socket path, short enough to dial, that nothing
// serves.
func missingSocket(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "none-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "none.sock")
}

// unixClient is a daemon client for srv.
func unixClient(srv *httptest.Server) *client.Client {
	return client.NewWithSocket(srv.Listener.Addr().String())
}

// ttyYes is the TTY probe tests use when they want the interactive
// code path. The real gate is pinned by TestApprove_NonTTYRefuses.
func ttyYes() bool { return true }

// divergedState is a review for project p whose devm.yaml changed.
func divergedState() *hostv1.ApproveReviewResponse {
	return &hostv1.ApproveReviewResponse{
		Project: "p", Diverged: true,
		CurrentDevmSha: "sha256:devm", CurrentMeSha: "absent", CurrentScriptSha: "sha256:script", CurrentMeScriptSha: "absent",
		Sections: []*hostv1.DiffSection{{
			Title: "devm.yaml",
			Lines: []*hostv1.DiffLine{{Kind: wire.DiffCtx, Text: "project:"}, {Kind: wire.DiffDel, Text: "  name: p1"}, {Kind: wire.DiffAdd, Text: "  name: p2"}},
		}},
	}
}

// runApproveAgainst runs approve against f, answering answer, and
// returns what it printed and its error.
func runApproveAgainst(f *fakeApproveDaemon, answer string, isTTY func() bool) (string, error) {
	var stdout, stderr bytes.Buffer
	err := runApprove(context.Background(), approveOpts{
		client: unixClient(f.Server), projectID: "p",
		stdin: strings.NewReader(answer), stdout: &stdout, stderr: &stderr,
		isTTY: isTTY,
	})
	return stdout.String(), err
}

func TestApprove_UnchangedPrintsAlreadyApprovedAndExits(t *testing.T) {
	f := newFakeApproveDaemon(t, &hostv1.ApproveReviewResponse{Project: "p", Diverged: false})
	defer f.Close()
	out, err := runApproveAgainst(f, "", ttyYes)
	require.NoError(t, err)
	assert.Contains(t, out, "already approved")
	assert.Equal(t, 0, f.approveHits, "no approve when unchanged")
}

func TestApprove_DivergedYesAdvancesSnapshot(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	out, err := runApproveAgainst(f, "y\n", ttyYes)
	require.NoError(t, err)
	assert.Contains(t, out, "devm.yaml")
	assert.Contains(t, out, "approved")
	assert.Equal(t, 1, f.approveHits)
	assert.True(t, proto.Equal(&hostv1.ApproveRequest{Project: "p", DevmSha: "sha256:devm", MeSha: "absent", ScriptSha: "sha256:script", MeScriptSha: "absent"},
		f.approveReq), "approve must name the hashes of the files the user reviewed: %v", f.approveReq)
}

func TestApprove_DivergedNoDoesNotAdvance(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	_, err := runApproveAgainst(f, "n\n", ttyYes)
	assert.EqualError(t, err, "not approved", "N answer must exit non-zero")
	assert.Equal(t, 0, f.approveHits)
}

func TestApprove_DivergedEOFDoesNotAdvance(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	_, err := runApproveAgainst(f, "", ttyYes)
	assert.Error(t, err, "EOF answer must exit non-zero")
	assert.Equal(t, 0, f.approveHits)
}

// TestApprove_NonTTYRefuses pins the human-presence contract: when
// stdin is piped (an agent, a script), approve refuses before any
// approve call. The gate exists specifically so an agent with
// shell access cannot self-approve its own config edits — pre-fix
// `echo y | devm approve` succeeded.
func TestApprove_NonTTYRefuses(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	out, err := runApproveAgainst(f, "y\n", func() bool { return false })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a terminal")
	assert.Equal(t, 0, f.approveHits, "non-TTY must never approve, even with 'y' on stdin")
	assert.Contains(t, out, "devm.yaml", "diff must still print so an operator can see what the agent tried to approve")
}

// TestApprove_NilIsTTYDefaultsToRefuse pins the fail-closed default:
// production sets isTTY explicitly, but any direct runApprove caller
// that leaves it nil (e.g. a future handler written without reading
// the comment) still gets the refusal rather than silent approval.
func TestApprove_NilIsTTYDefaultsToRefuse(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	_, err := runApproveAgainst(f, "y\n", nil)
	require.Error(t, err)
	assert.Equal(t, 0, f.approveHits)
}

// A daemon that is down says so, as every other command does, not as
// a failed dial.
func TestApprove_DaemonDown(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runApprove(context.Background(), approveOpts{
		client: client.NewWithSocket(missingSocket(t)), projectID: "p",
		stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr,
	})
	var down *client.DaemonDownError
	require.ErrorAs(t, err, &down)
}

// A refusal from the daemon (here: the files changed during the
// review) is shown as the daemon wrote it.
func TestApprove_RefusalIsVerbatim(t *testing.T) {
	const text = "devm.yaml changed while you were reviewing; re-run `devm approve`"
	mux := http.NewServeMux()
	mux.HandleFunc("/project/approve/review", func(w http.ResponseWriter, r *http.Request) {
		writeProto(t, w, divergedState())
	})
	mux.HandleFunc("/project/approve", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(text))
	})
	srv := unixTestServer(mux)
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	err := runApprove(context.Background(), approveOpts{
		client: unixClient(srv), projectID: "p",
		stdin: strings.NewReader("y\n"), stdout: &stdout, stderr: &stderr, isTTY: ttyYes,
	})
	require.EqualError(t, err, text)
}

// The daemon's review is printed as it sent it: its warnings above
// the diff, each line with its color and prefix, and its summary
// right before the prompt.
func TestApprove_PrintsTheDaemonsReview(t *testing.T) {
	review := divergedState()
	review.Sections = []*hostv1.DiffSection{
		{
			Title:    "devm.sh",
			Warnings: []string{"devm.sh line 2 adds a tab"},
			Lines: []*hostv1.DiffLine{
				{Kind: wire.DiffCtx, Text: "a"}, {Kind: wire.DiffDel, Text: "b"},
				{Kind: wire.DiffAdd, Text: "\x1b[7m\\t\x1b[27mc"}, {Kind: wire.DiffNote, Text: `\ No newline at end of file`},
			},
		},
		{Title: "devm.me.sh", Lines: []*hostv1.DiffLine{{Kind: wire.DiffNote, Text: "(current: empty file)"}}},
	}
	review.Summary = []string{"1 added line holds a tab (devm.sh: 2)."}
	f := newFakeApproveDaemon(t, review)
	defer f.Close()
	out, err := runApproveAgainst(f, "n\n", ttyYes)
	require.EqualError(t, err, "not approved")
	assert.Equal(t, "\x1b[1;33mwarning:\x1b[0m devm.sh line 2 adds a tab\n"+
		"\n--- devm.sh (approved)\n+++ devm.sh (current)\n"+
		" a\n\x1b[31m-b\x1b[0m\n\x1b[32m+\x1b[7m\\t\x1b[27mc\x1b[0m\n\x1b[7m\\ No newline at end of file\x1b[27m\n"+
		"\n--- devm.me.sh (approved)\n+++ devm.me.sh (current)\n\x1b[7m(current: empty file)\x1b[27m\n"+
		"\n\x1b[1;33mwarning:\x1b[0m 1 added line holds a tab (devm.sh: 2).\n"+
		"\nApprove these changes? [y/N] ", out)
}

// A daemon that reports changes but sends no review of them (one from
// another build) fails the approval: the user would approve changes
// they were not shown.
func TestApprove_DivergedWithoutAReviewFails(t *testing.T) {
	review := divergedState()
	review.Sections = nil
	f := newFakeApproveDaemon(t, review)
	defer f.Close()
	out, err := runApproveAgainst(f, "y\n", ttyYes)
	require.EqualError(t, err, "approve-state: the daemon reported changes but sent no review of them")
	assert.NotContains(t, out, "Approve these changes?")
	assert.Equal(t, 0, f.approveHits)
}

// A review line of a kind approve does not know fails the approval
// instead of being shown some other way.
func TestApprove_UnknownLineKindFails(t *testing.T) {
	review := divergedState()
	review.Sections = []*hostv1.DiffSection{{Title: "devm.sh", Lines: []*hostv1.DiffLine{{Kind: "moved", Text: "x"}}}}
	f := newFakeApproveDaemon(t, review)
	defer f.Close()
	out, err := runApproveAgainst(f, "y\n", ttyYes)
	require.EqualError(t, err, `approve-state: devm.sh: a diff line of unknown kind "moved"`)
	assert.NotContains(t, out, "Approve these changes?")
	assert.Equal(t, 0, f.approveHits)
}

// After approving a devm.yaml that does not parse, approve says start
// and reconcile will refuse it, with the parse error shown, not acted
// on.
func TestApprove_WarnsAfterApprovingAConfigThatDoesNotParse(t *testing.T) {
	f := newFakeApproveDaemon(t, divergedState())
	defer f.Close()
	parseErr := "parse devm.yaml: yaml: line 3: did not find expected node content \x1b[2K"
	f.approvedConfigError = &parseErr
	out, err := runApproveAgainst(f, "y\n", ttyYes)
	require.NoError(t, err)
	approved := strings.Index(out, "approved.")
	warning := strings.Index(out, "the approved devm.yaml does not parse")
	require.NotEqual(t, -1, warning, out)
	assert.Less(t, approved, warning, "the warning follows the approval")
	assert.Contains(t, out, "`devm start` and `devm reconcile` will refuse it")
	assert.Contains(t, out, `did not find expected node content <U+001B>[2K`)
}
