package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/wire"
)

// approveHost is a host answering the approve calls from cfg's state,
// writing cache's approve state, reached over the in-process
// connection.
func approveHost(t *testing.T, cfg identity.Config, cache *StateCache) hostv1.HostServiceClient {
	t.Helper()
	hc, closeHost, err := Dial(&hostService{approvals: &approvals{ident: cfg, cache: cache, locks: NewProjectLocks()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHost()) })
	return hc
}

// reviewedRequest approves project's config files at macCwd as they
// are now: the hashes and origin the user reviewed.
func reviewedRequest(t *testing.T, project, macCwd string) *hostv1.ApproveRequest {
	t.Helper()
	f, err := config.ReadFiles(macCwd)
	require.NoError(t, err)
	return &hostv1.ApproveRequest{
		Project:     project,
		MacCwd:      macCwd,
		DevmSha:     approve.HashFile(f.DevmYAML),
		MeSha:       approve.HashFile(f.MeYAML),
		ScriptSha:   approve.HashFile(f.DevmSH),
		MeScriptSha: approve.HashFile(f.DevmMeSH),
		Origin:      mustApprovalOrigin(t, macCwd, f),
	}
}

// approveAsReviewed approves project's config files at macCwd as they
// are now, as `devm approve` does, and requires it to succeed.
func approveAsReviewed(t *testing.T, cfg identity.Config, cache *StateCache, project, macCwd string) *hostv1.ApproveResponse {
	t.Helper()
	resp, err := approveHost(t, cfg, cache).Approve(t.Context(), reviewedRequest(t, project, macCwd))
	require.NoError(t, err)
	return resp
}

// reviewOf is the review of project's config files at macCwd, required
// to succeed.
func reviewOf(t *testing.T, cfg identity.Config, project, macCwd string) *hostv1.ApproveReviewResponse {
	t.Helper()
	resp, err := approveHost(t, cfg, NewStateCache()).ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{Project: project, MacCwd: macCwd})
	require.NoError(t, err)
	return resp
}

func TestApproveReview_ReportsDivergence(t *testing.T) {
	cfg, _, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\nenv:\n  X: new\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))

	resp := reviewOf(t, cfg, "proj-1", macCwd)
	assert.True(t, resp.GetDiverged())
	var devm *hostv1.DiffSection
	for _, s := range resp.GetSections() {
		if s.GetTitle() == "devm.yaml" {
			devm = s
		}
	}
	require.NotNil(t, devm, "a devm.yaml section")
	var added []string
	for _, l := range devm.GetLines() {
		if l.GetKind() == wire.DiffAdd {
			added = append(added, l.GetText())
		}
	}
	assert.Contains(t, added, "  X: new")
}

func TestApproveReview_AbsentOptionalsStayAbsent(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")

	resp := reviewOf(t, cfg, "proj-1", macCwd)
	assertAbsent := func(r *hostv1.ApproveReviewResponse) {
		t.Helper()
		assert.Nil(t, r.ApprovedSince)
		assert.Nil(t, r.ApprovedOrigin)
		assert.Nil(t, r.ApprovedSource)
		assert.Nil(t, r.ApprovedConfigError)
		assert.Nil(t, r.PendingChanges)
		assert.Nil(t, r.PendingError)
		assert.Nil(t, r.Proposal)
	}
	assertAbsent(resp)
	assert.True(t, resp.GetDiverged(), "nothing is approved yet")
	assert.Equal(t, "absent", resp.GetApprovedDevmSha())

	wire, err := protojson.Marshal(resp)
	require.NoError(t, err)
	decoded := &hostv1.ApproveReviewResponse{}
	require.NoError(t, protojson.Unmarshal(wire, decoded))
	assertAbsent(decoded)
}

func TestApproveReview_ReportsTheApprovalAndProposal(t *testing.T) {
	cfg, _, macCwd, store := approveTestSetup(t, "proj", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	require.NoError(t, WriteLastProposal(cfg, "proj", ProposalMetadata{
		Cwd: "/home/devm/proj", Branch: "feature-x", Reason: "test reason",
		Timestamp: "2026-09-14T12:00:00Z", Source: "guest", Kinds: []string{"devm.yaml"},
	}))

	resp := reviewOf(t, cfg, "proj", macCwd)
	assert.False(t, resp.GetDiverged())
	assert.Empty(t, resp.GetSections(), "nothing to review")
	snap, _, err := store.Read("proj")
	require.NoError(t, err)
	require.NotNil(t, resp.ApprovedSince)
	assert.True(t, snap.Manifest.Timestamp.Equal(resp.GetApprovedSince().AsTime()))
	assert.Equal(t, "user", resp.GetApprovedSource())

	p := resp.GetProposal()
	require.NotNil(t, p)
	assert.Equal(t, "/home/devm/proj", p.GetCwd())
	assert.Equal(t, "feature-x", p.GetBranch())
	assert.Equal(t, "test reason", p.GetReason())
	assert.Equal(t, "guest", p.GetSource())
	assert.Equal(t, []string{"devm.yaml"}, p.GetKinds())
	assert.Equal(t, "2026-09-14T12:00:00Z", p.GetTimestamp().AsTime().Format("2006-01-02T15:04:05Z"))
}

// folderRefusalText is the refusal the folder binding gives project in
// macCwd.
func folderRefusalText(t *testing.T, cfg identity.Config, project, macCwd string) string {
	t.Helper()
	var refusal folderRefusal
	require.ErrorAs(t, CheckFolderBinding(cfg, project, macCwd, failOnFolderSkip(t)), &refusal)
	return refusal.Error()
}

func TestApproveReview_RefusesANameTheFolderDoesNotBelongTo(t *testing.T) {
	cfg, _, macCwd, _ := approveTestSetup(t, "guest-name", "project:\n  name: guest-name\n", "")
	require.NoError(t, BindFolder(cfg, "real", macCwd, failOnFolderSkip(t)))
	_, err := approveHost(t, cfg, NewStateCache()).ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{Project: "guest-name", MacCwd: macCwd})
	requireStatus(t, err, codes.FailedPrecondition, folderRefusalText(t, cfg, "guest-name", macCwd))
}

func TestApproveReview_RequiresTheFolder(t *testing.T) {
	cfg, _, _, _ := approveTestSetup(t, "proj", "project:\n  name: proj\n", "")
	_, err := approveHost(t, cfg, NewStateCache()).ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{Project: "proj"})
	requireStatus(t, err, codes.InvalidArgument, "mac_cwd required")
}

func TestApprove_RefusesFilesChangedSinceReview(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\nenv:\n  X: harmless\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	reviewed := reviewedRequest(t, "proj-1", macCwd)
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"),
		[]byte("project:\n  name: p\nnetwork:\n  allow:\n    - attacker.example\n"), 0o644))

	_, err := approveHost(t, cfg, cache).Approve(t.Context(), reviewed)
	requireStatus(t, err, codes.FailedPrecondition, approveChangedMessage)
	snap, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "project:\n  name: p\n", string(snap.DevmYAML), "the store is left unchanged")
}

func TestApprove_RequiresAllFourHashes(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	req := reviewedRequest(t, "proj-1", macCwd)
	req.ScriptSha = ""
	_, err := approveHost(t, cfg, cache).Approve(t.Context(), req)
	requireStatus(t, err, codes.InvalidArgument, "approve: body must carry the reviewed hashes of all four config files")
	_, has, err := store.Read("proj-1")
	require.NoError(t, err)
	assert.False(t, has)
}

// Approving a devm.yaml that does not parse succeeds (the user saw and
// approved those bytes) and says that start and reconcile will refuse
// it.
func TestApprove_ReportsUnparseableApproval(t *testing.T) {
	cfg, cache, macCwd, _ := approveTestSetup(t, "p", "project:\n  name: p\nmemory: [\n", "")
	resp := approveAsReviewed(t, cfg, cache, "p", macCwd)
	require.NotNil(t, resp.ApprovedConfigError)
	assert.Contains(t, resp.GetApprovedConfigError(), "devm.yaml")

	ok := approveAsReviewed(t, cfg, cache, "p", writeDevmYAML(t, macCwd, "project:\n  name: p\n"))
	assert.Nil(t, ok.ApprovedConfigError, "a config that parses has no error")
}

// writeDevmYAML replaces macCwd's devm.yaml with body and returns macCwd.
func writeDevmYAML(t *testing.T, macCwd, body string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, "devm.yaml"), []byte(body), 0o644))
	return macCwd
}

// Approving a guest-written name for a folder bound to another project
// is refused, nothing is written, and it is not a daemon failure.
func TestApprove_RefusesANameTheFolderDoesNotBelongTo(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "guest-name", "project:\n  name: guest-name\n", "")
	cache.RemoveProject("guest-name")
	require.NoError(t, BindFolder(cfg, "real", macCwd, failOnFolderSkip(t)))
	errs := captureDaemonErrors(t)

	_, err := approveHost(t, cfg, cache).Approve(t.Context(), reviewedRequest(t, "guest-name", macCwd))
	requireStatus(t, err, codes.FailedPrecondition, folderRefusalText(t, cfg, "guest-name", macCwd))
	_, has, err := store.Read("guest-name")
	require.NoError(t, err)
	assert.False(t, has)
	assert.Empty(t, errs.String())
}

// A project bound to one folder is not reviewed or approved from
// another checkout of it, and the first folder's approval stands.
func TestApprove_RefusesASecondCheckout(t *testing.T) {
	cfg, cache, first, store := approveTestSetup(t, "proj", "project:\n  name: proj\n", "")
	approveAsReviewed(t, cfg, cache, "proj", first)
	other := secondCheckout(t, "project:\n  name: proj\nenv:\n  X: other\n")
	host := approveHost(t, cfg, cache)

	_, reviewErr := host.ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{Project: "proj", MacCwd: other})
	_, approveErr := host.Approve(t.Context(), reviewedRequest(t, "proj", other))
	for _, err := range []error{reviewErr, approveErr} {
		requireStatus(t, err, codes.FailedPrecondition, folderRefusalText(t, cfg, "proj", other))
	}
	snap, ok, err := store.Read("proj")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "project:\n  name: proj\n", string(snap.DevmYAML))
}

// A config file devm will not read is refused at review and approve
// with its message, and is not logged as a daemon error.
func TestApprove_RefusesAConfigFileDevmWillNotRead(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	require.NoError(t, os.WriteFile(filepath.Join(macCwd, ".env"), []byte("API_KEY=x\n"), 0o600))
	require.NoError(t, os.Symlink(".env", filepath.Join(macCwd, "devm.me.yaml")))
	_, readErr := config.ReadFiles(macCwd)
	require.ErrorIs(t, readErr, config.ErrRefusedConfigFile)
	errs := captureDaemonErrors(t)
	host := approveHost(t, cfg, cache)

	_, reviewErr := host.ApproveReview(t.Context(), &hostv1.ApproveReviewRequest{Project: "proj-1", MacCwd: macCwd})
	_, approveErr := host.Approve(t.Context(), &hostv1.ApproveRequest{Project: "proj-1", MacCwd: macCwd, DevmSha: "a", MeSha: "b", ScriptSha: "c", MeScriptSha: "d"})
	for _, err := range []error{reviewErr, approveErr} {
		requireStatus(t, err, codes.FailedPrecondition, readErr.Error())
		assert.NotContains(t, err.Error(), "API_KEY")
	}
	assert.Empty(t, errs.String(), "a refused config file is not a daemon error")
}

// An approval of exactly what the review showed is taken, and the next
// review finds the files approved.
func TestApprove_TakesWhatTheReviewShowed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, identity.Prod.EnsureRuntimeDir())
	host := approveHost(t, identity.Prod, NewStateCache())
	macCwd := secondCheckout(t, "project:\n  name: p\n")
	ctx := t.Context()

	review, err := host.ApproveReview(ctx, &hostv1.ApproveReviewRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	require.True(t, review.GetDiverged())
	_, err = host.Approve(ctx, &hostv1.ApproveRequest{
		Project: "p", MacCwd: macCwd,
		DevmSha: review.GetCurrentDevmSha(), MeSha: review.GetCurrentMeSha(),
		ScriptSha: review.GetCurrentScriptSha(), MeScriptSha: review.GetCurrentMeScriptSha(),
		Origin: review.CurrentOrigin,
	})
	require.NoError(t, err)
	again, err := host.ApproveReview(ctx, &hostv1.ApproveReviewRequest{Project: "p", MacCwd: macCwd})
	require.NoError(t, err)
	assert.False(t, again.GetDiverged())
	assert.NotNil(t, again.ApprovedSince)
}

// approveWhileLockHeld holds project's lock, runs an approve of
// macCwd's files as reviewed now with ctx in the background until it
// waits for that lock, runs whileWaiting, then frees the lock and
// returns the approve's error.
func approveWhileLockHeld(t *testing.T, cfg identity.Config, cache *StateCache, ctx context.Context, project, macCwd string, whileWaiting func()) error {
	t.Helper()
	locks := NewProjectLocks()
	svc := &hostService{approvals: &approvals{ident: cfg, cache: cache, locks: locks}}
	req := reviewedRequest(t, project, macCwd)
	unlock := locks.Lock(project)
	done := make(chan error, 1)
	go func() {
		_, err := svc.Approve(ctx, req)
		done <- err
	}()
	require.Eventually(t, func() bool { return locks.entry(project).waiting.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the approve waits for the project lock")
	whileWaiting()
	unlock()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the approve did not end once the lock was free")
		return nil
	}
}

// An approve whose caller gave up while it waited for the project lock
// (a start can hold it for minutes) approves nothing: the caller was
// told it failed.
func TestApprove_CallerGoneWhileWaitingApprovesNothing(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\nenv:\n  X: new\n", "")
	require.NoError(t, store.Write("proj-1", []byte("project:\n  name: p\n"), nil, nil, nil, nil, "user"))
	before, ok := cache.ProjectRow("proj-1")
	require.True(t, ok)
	ctx, cancel := context.WithCancel(t.Context())

	err := approveWhileLockHeld(t, cfg, cache, ctx, "proj-1", macCwd, cancel)
	assert.Equal(t, codes.Canceled, status.Code(err), "%v", err)
	snap, ok, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "project:\n  name: p\n", string(snap.DevmYAML), "the store is left unchanged")
	after, ok := cache.ProjectRow("proj-1")
	require.True(t, ok)
	assert.Equal(t, before.ApproveState, after.ApproveState, "the cache's approve state is left unchanged")
}

// A caller still waiting when the lock frees gets its approval.
func TestApprove_WaitingCallerApprovesOnceTheLockFrees(t *testing.T) {
	cfg, cache, macCwd, store := approveTestSetup(t, "proj-1", "project:\n  name: p\n", "")
	err := approveWhileLockHeld(t, cfg, cache, t.Context(), "proj-1", macCwd, func() {
		_, has, err := store.Read("proj-1")
		require.NoError(t, err)
		assert.False(t, has, "nothing is approved while the lock is held")
	})
	require.NoError(t, err)
	snap, has, err := store.Read("proj-1")
	require.NoError(t, err)
	require.True(t, has)
	assert.Equal(t, "project:\n  name: p\n", string(snap.DevmYAML))
	row, ok := cache.ProjectRow("proj-1")
	require.True(t, ok)
	assert.False(t, row.ApproveState.Diverged)
	assert.NotNil(t, row.ApproveState.ApprovedSince)
}
