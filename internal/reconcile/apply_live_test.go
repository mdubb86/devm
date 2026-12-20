package reconcile

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/sandbox/tart"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setAllowlistCall records one fakeAllowlistSetter.SetAllowlist
// invocation.
type setAllowlistCall struct {
	Name string
	Cfg  schema.Config
}

// fakeAllowlistSetter implements AllowlistSetter, capturing every
// SetAllowlist call so a test can assert batching (one call carrying
// the whole config) instead of a per-change dispatch.
type fakeAllowlistSetter struct {
	calls []setAllowlistCall
}

func (f *fakeAllowlistSetter) SetAllowlist(ctx context.Context, name string, cfg schema.Config) error {
	f.calls = append(f.calls, setAllowlistCall{Name: name, Cfg: cfg})
	return nil
}

// fakeTartForApplyLive returns a *tart.Tart pointing at a shell script
// that records every invocation's argv (space-joined) as one line in
// the returned call-log file, then exits 0. Use countCalls to inspect
// which operations ran (bundle pipe via `exec -i`, dispatcher via
// install-templates.sh, etc.) without needing a mock interface —
// *tart.Tart's Path field is already the seam the rest of the test
// suite uses.
func fakeTartForApplyLive(t *testing.T, dir string) (*tart.Tart, string) {
	t.Helper()
	log := filepath.Join(dir, "tart-calls.txt")
	stdinLog := stdinLogPath(log)
	bin := filepath.Join(dir, "fake-tart")
	// argv goes to log (unchanged shape — countCalls' line-based counting
	// depends on this file containing ONLY argv lines). Any piped stdin
	// (binary bundle tars, etc.) is dumped to a SEPARATE file — mixing it
	// into log would let a coincidental substring match inside a
	// bundle's tar payload (e.g. an embedded filename like
	// "install-templates.sh") corrupt countCalls' counts.
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncat >> " + stdinLog + "\nexec true\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	return tr, log
}

// stdinLogPath derives the sibling file fakeTartForApplyLive dumps piped
// stdin bodies into, given the argv log path it returned.
func stdinLogPath(log string) string {
	return log + ".stdin"
}

// logContains reports whether any stdin body piped to the fake tart
// (e.g. a bundle tar delivered via ExecStdin) contains substr. logPath
// is the argv-log path returned by fakeTartForApplyLive.
func logContains(t *testing.T, logPath, substr string) bool {
	t.Helper()
	data, err := os.ReadFile(stdinLogPath(logPath))
	if os.IsNotExist(err) {
		return false
	}
	require.NoError(t, err)
	return strings.Contains(string(data), substr)
}

// countCalls returns how many recorded invocations in logPath contain
// substr. Missing log file (nothing was ever called) counts as zero.
func countCalls(t *testing.T, logPath, substr string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func TestApplyLive_SkipsRecreateKinds(t *testing.T) {
	dir := t.TempDir()
	tr, _ := fakeTartForApplyLive(t, dir)
	err := ApplyLive(context.Background(), tr, "x", []Change{
		{Kind: KindImageChange},
	}, schema.Config{}, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	assert.NoError(t, err)
}

func TestApplyLive_PortKindsAreNoOps(t *testing.T) {
	// Port kinds no longer trigger sbx publish; they are silently accepted
	// (host<->guest port publishing is softnet's ingress listeners, not
	// applied here).
	dir := t.TempDir()
	tr, _ := fakeTartForApplyLive(t, dir)
	err := ApplyLive(context.Background(), tr, "x", []Change{
		{Kind: KindPortAdd, Service: "api", Key: "8080", New: "8080"},
		{Kind: KindPortRemove, Service: "api", Key: "8080", Old: "8080"},
		{Kind: KindPortChange, Service: "api", Key: "9090", Old: "8080", New: "9090"},
	}, schema.Config{}, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	assert.NoError(t, err)
}

// TestApplyLive_EnvChange_PipesBundle_NoWorkspaceWrite is a regression
// test for the bundle refactor: ApplyLive on an env change must pipe a
// bundle to the guest via ExecStdin — NOT write repoRoot/.devm/ files on
// the host. If we ever regress and write to the workspace, the user's
// project tree gets devm-internal state, which the whole bundle
// refactor exists to prevent.
func TestApplyLive_EnvChange_PipesBundle_NoWorkspaceWrite(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Env:     map[string]schema.EnvValue{"FOO": {Literal: "new"}},
	}

	err := ApplyLive(context.Background(), tr, "p-vm", []Change{
		{Kind: KindEnvChange, Key: "FOO", Old: "old", New: "new"},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)

	// No host-side .devm/ writes.
	_, statErr := os.Stat(filepath.Join(dir, ".devm"))
	require.True(t, os.IsNotExist(statErr),
		"ApplyLive must NOT write .devm/ to the workspace; got: %v", statErr)

	// Bundle piped via ExecStdin (`tart exec -i ...`), exactly once, and
	// no dispatcher run (no template changes in this case).
	assert.Equal(t, 1, countCalls(t, log, "exec -i"), "expected one ExecStdin (bundle pipe) call")
	assert.Equal(t, 0, countCalls(t, log, "install-templates.sh"), "no template changes; dispatcher must not run")
}

// An approved devm.sh body edit reaches the running guest as one bundle
// pipe carrying the new bytes, and nothing else runs in the guest: not
// the template dispatcher, and not the user's install().
func TestApplyLive_ScriptChange_ShipsTheApprovedScriptOnly(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{
		Project:   schema.Project{Name: "p"},
		Functions: []string{"install"},
		Files: schema.ConfigFiles{
			DevmYAML: []byte("project: {name: p}\n"),
			DevmSH:   []byte("install() { touch /var/tmp/APPROVED-BODY-B; }\n"),
		},
	}

	err := ApplyLive(context.Background(), tr, "p-vm", []Change{
		{Kind: KindScriptChange, Key: "devm.sh"},
		{Kind: KindScriptRemove, Key: "devm.me.sh"},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)

	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	require.Len(t, lines, 1, "only the bundle pipe runs in the guest; got %q", lines)
	assert.Contains(t, lines[0], "exec -i p-vm")
	assert.Contains(t, lines[0], devmbundle.GuestInstallScript)
	piped, err := os.ReadFile(stdinLogPath(log))
	require.NoError(t, err)
	entries := map[string]string{}
	tr2 := tar.NewReader(bytes.NewReader(piped))
	for {
		h, err := tr2.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr2)
		require.NoError(t, err)
		entries[h.Name] = string(body)
	}
	assert.Equal(t, string(cfg.Files.DevmSH), entries["devm.sh"], "the bundle carries the approved devm.sh")
	assert.NotContains(t, entries, "devm.me.sh")
	assert.Equal(t, "devm.sh\n", entries["user-scripts/manifest"], "install.sh removes the deleted devm.me.sh")
}

// The bundle pipe runs under the project lock and waits on the guest,
// so a guest that never finishes install.sh is killed at the host's
// deadline rather than holding the lock until the caller gives up.
func TestApplyLive_HungBundlePipeEndsAtTheHostDeadline(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-tart")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 600\n"), 0o755))
	tr := tart.New()
	tr.Path = bin
	prev := guestInstallTimeout
	guestInstallTimeout = 2 * time.Second
	t.Cleanup(func() { guestInstallTimeout = prev })

	start := time.Now()
	err := ApplyLive(context.Background(), tr, "p-vm", []Change{{Kind: KindEnvAdd, Key: "A", New: "1"}},
		schema.Config{Project: schema.Project{Name: "p"}}, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 30*time.Second, "the pipe ends at the deadline, not when the guest returns")
}

// The template dispatcher also waits on the guest under the lock, with
// the same bound.
func TestApplyLive_HungTemplateDispatcherEndsAtTheHostDeadline(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.tmpl"), []byte("hello\n"), 0o644))
	bin := filepath.Join(dir, "fake-tart")
	script := "#!/bin/sh\ncase \"$*\" in *install-templates.sh*) exec sleep 600;; esac\ncat >/dev/null\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	tr := tart.New()
	tr.Path = bin
	prev := guestInstallTimeout
	guestInstallTimeout = 2 * time.Second
	t.Cleanup(func() { guestInstallTimeout = prev })
	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Port: 80, Templates: []schema.Template{{Source: "foo.tmpl", Output: "/etc/foo"}}},
		}),
	}

	start := time.Now()
	err := ApplyLive(context.Background(), tr, "p-vm", []Change{{Kind: KindTemplateChange, Service: "web", Detail: "/etc/foo", New: "installed"}},
		cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "install-templates")
	assert.Less(t, time.Since(start), 30*time.Second)
}

func TestApplyLive_EnvAddAndRemove_AlsoPipeBundle_NoWorkspaceWrite(t *testing.T) {
	for _, kind := range []ChangeKind{KindEnvAdd, KindEnvRemove} {
		dir := t.TempDir()
		tr, log := fakeTartForApplyLive(t, dir)
		cfg := schema.Config{Env: map[string]schema.EnvValue{"K": {Literal: "v"}}}
		err := ApplyLive(context.Background(), tr, "x", []Change{
			{Kind: kind, Key: "K", New: "v"},
		}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
		require.NoError(t, err, "kind=%v", kind)

		_, statErr := os.Stat(filepath.Join(dir, ".devm"))
		require.True(t, os.IsNotExist(statErr), ".devm/ must not be written for kind=%v; got: %v", kind, statErr)
		assert.Equal(t, 1, countCalls(t, log, "exec -i"), "expected one ExecStdin call for kind=%v", kind)
	}
}

func TestApplyLive_MultipleEnvChanges_SingleBundlePipe(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{Env: map[string]schema.EnvValue{"A": {Literal: "1"}, "B": {Literal: "2"}, "C": {Literal: "3"}}}
	err := ApplyLive(context.Background(), tr, "x", []Change{
		{Kind: KindEnvAdd, Key: "A", New: "1"},
		{Kind: KindEnvChange, Key: "B", Old: "x", New: "2"},
		{Kind: KindEnvAdd, Key: "C", New: "3"},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, countCalls(t, log, "exec -i"), "multiple env changes must still coalesce into a single bundle pipe")
}

// TestApplyLive_PathChange_PipesBundle_NoWorkspaceWrite is a regression
// test for test_35 (e2e): a path-only change (no accompanying env
// change) must still trigger the bundle rebuild + pipe, because
// render.RenderEtcEnvironment folds cfg.Path into /etc/environment's
// PATH= line — there's no separate path-only artifact. Before this
// fix, ApplyLive's switch had no case for KindPathChange, so a
// path-only reconcile silently did nothing: the guest's /etc/environment
// was never rewritten and the next shell never saw the new PATH.
func TestApplyLive_PathChange_PipesBundle_NoWorkspaceWrite(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{Path: []string{"/workspace/bin"}}

	err := ApplyLive(context.Background(), tr, "p-vm", []Change{
		{Kind: KindPathChange, Old: "", New: "/workspace/bin"},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)

	_, statErr := os.Stat(filepath.Join(dir, ".devm"))
	require.True(t, os.IsNotExist(statErr),
		"ApplyLive must NOT write .devm/ to the workspace; got: %v", statErr)
	assert.Equal(t, 1, countCalls(t, log, "exec -i"), "path-only change must still pipe a bundle")
}

// TestApplyLive_RestartVMChange_NotLiveApplied pins that a
// BucketRestartVM kind (e.g. KindMemoryChange) is skipped by ApplyLive
// entirely: the caller routes it through the recreate path (VM stop +
// cold start) instead of a live pipe.
func TestApplyLive_RestartVMChange_NotLiveApplied(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
	}

	err := ApplyLive(context.Background(), tr, "p-vm", []Change{
		{Kind: KindMemoryChange},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)

	_, statErr := os.Stat(filepath.Join(dir, ".devm"))
	assert.True(t, os.IsNotExist(statErr), "ApplyLive must not touch the workspace")
	assert.Equal(t, 0, countCalls(t, log, "exec -i"),
		"KindMemoryChange is BucketRestartVM, not BucketLive — ApplyLive must not pipe a bundle for it")
}

func TestApplyLive_NoEnvOrTemplateChange_DoesNotPipeBundle(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	err := ApplyLive(context.Background(), tr, "x", []Change{
		{Kind: KindImageChange},
	}, schema.Config{}, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, countCalls(t, log, "exec -i"), "apply_live should not pipe a bundle when there's no env or template change")
	_, statErr := os.Stat(filepath.Join(dir, ".devm"))
	assert.True(t, os.IsNotExist(statErr), "apply_live should not touch the workspace when there's no env or template change")
}

func TestApplyLive_TemplateChange_PipesBundleThenInvokesDispatcher(t *testing.T) {
	dir := t.TempDir()
	// Provide the source template file so devmbundle.Build's render step
	// (RenderTemplates reads sources relative to repoRoot) succeeds.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.tmpl"), []byte("hello\n"), 0o644))

	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Port: 80, Templates: []schema.Template{{Source: "foo.tmpl", Output: "/etc/foo"}}},
			"api": {Port: 81, Templates: []schema.Template{{Source: "foo.tmpl", Output: "/etc/bar"}}},
		}),
	}

	tr, log := fakeTartForApplyLive(t, dir)

	changes := []Change{
		{Kind: KindTemplateChange, Service: "web", Detail: "/etc/foo", New: "installed"},
		{Kind: KindTemplateChange, Service: "api", Detail: "/etc/bar", New: "installed"},
	}
	templates := map[string]string{"00-api-bar.sh": "API-INSTALLER", "01-web-foo.sh": "WEB-INSTALLER"}
	assert.NoError(t, ApplyLive(context.Background(), tr, "x-sbx", changes, cfg, templates, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil))
	assert.True(t, logContains(t, log, "API-INSTALLER") && logContains(t, log, "WEB-INSTALLER"), "the bundle carries the given installers")

	// Bundle piped exactly once regardless of how many templates changed...
	assert.Equal(t, 1, countCalls(t, log, "exec -i"), "expected exactly one bundle pipe")
	// ...followed by exactly one dispatcher invocation.
	assert.Equal(t, 1, countCalls(t, log, "install-templates.sh"), "expected exactly one dispatcher invocation")

	// No host-side .devm/ writes — templates are packed into the bundle,
	// not written to the workspace.
	_, statErr := os.Stat(filepath.Join(dir, ".devm"))
	assert.True(t, os.IsNotExist(statErr), "ApplyLive must NOT write .devm/ to the workspace; got: %v", statErr)
}

// TestApplyLive_TemplateChange_WarnsPerTemplateInTheDaemonLog: each
// applied template change leaves a WARN record about the request's
// project, so `devm logs --project` shows which services may need a
// restart.
func TestApplyLive_TemplateChange_WarnsPerTemplateInTheDaemonLog(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.tmpl"), []byte("hello\n"), 0o644))
	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"web": {Port: 80, Templates: []schema.Template{{Source: "foo.tmpl", Output: "/etc/foo"}}},
		}),
	}
	tr, _ := fakeTartForApplyLive(t, dir)
	changes := []Change{
		{Kind: KindTemplateChange, Service: "web", Detail: "/etc/foo", New: "installed"},
		{Kind: KindTemplateChange, Service: "web", Detail: "/etc/baz", Old: "a", New: "b"},
		{Kind: KindTemplateChange, Service: "api", Detail: "/etc/gone", Old: "a"},
	}
	records := captureRecords(t)
	ctx := daemonlog.WithProject(context.Background(), "p")
	require.NoError(t, ApplyLive(ctx, tr, "x-sbx", changes, cfg, map[string]string{"01-web-foo.sh": "W"}, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil))

	var warns []logstore.Record
	for _, r := range records() {
		if strings.HasPrefix(r.Msg, "template ") {
			warns = append(warns, r)
		}
	}
	want := []string{
		"template /etc/foo (service web) installed; restart consuming services in the shell if needed.",
		"template /etc/baz (service web) updated; restart consuming services in the shell if needed.",
		"template /etc/gone removed from config; sandbox file persists until recreate.",
	}
	require.Len(t, warns, len(want))
	for i, r := range warns {
		assert.Equal(t, want[i], r.Msg)
		assert.Equal(t, "WARN", r.Level)
		assert.Equal(t, "p", r.Project)
	}
}

// TestApplyLive_RepoLabelChange_RebuildsBundleAndUpdatesMutagen is a
// regression test: a live repo label rename (KindRepoChange, Field
// "Label") must rebuild the bundle — so commands.json's guestPath and
// /etc/environment's $WORKSPACE reflect the rename — IN ADDITION TO
// updating the mutagen session. Before this fix, KindRepoChange only
// routed to the mutagen branch, leaving the bundle (and thus `run
// <name>` from the new label's directory) stale.
func TestApplyLive_RepoLabelChange_RebuildsBundleAndUpdatesMutagen(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{Project: schema.Project{Name: "p"}}

	changes := []Change{
		{
			Kind: KindRepoChange, Op: OpMutate, Field: "Label",
			RepoBefore: &schema.RepoConfig{URL: strPtr("git@example.com:a/lib.git"), Label: strPtr("old")},
			RepoAfter:  &schema.RepoConfig{URL: strPtr("git@example.com:a/lib.git"), Label: strPtr("new")},
		},
	}
	require.NoError(t, ApplyLive(context.Background(), tr, "x-sbx", changes, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil))

	// Bundle rebuilt: the repo change alone (no accompanying env/path
	// change) must set bundleRebuildNeeded, or the guest's commands.json
	// guestPath goes stale after a rename.
	assert.Equal(t, 1, countCalls(t, log, "install.sh"), "expected exactly one bundle rebuild pipe")
	// Mutagen path also fired: renameRepoLabel's moveGuestDir ran as a
	// second, distinct ExecStdin call.
	assert.Equal(t, 2, countCalls(t, log, "exec -i"), "expected bundle pipe + mutagen guest-dir move")
	assert.True(t, logContains(t, log, "/home/devm/old") && logContains(t, log, "/home/devm/new"),
		"mutagen path must move the guest dir from the old label to the new one")
}

// TestApplyLive_ServiceDirectChangeAlone_DoesNotExec pins the softnet
// cutover: a KindServiceDirectChange no longer applies anything in-guest
// (no svc_ingress nft chain, no ExecStdin call at all) — ingress for
// direct services is pushed to softnet's expose map by the daemon's
// reconcile handler instead.
func TestApplyLive_ServiceDirectChangeAlone_DoesNotExec(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{
		Docker:  &schema.DockerConfig{Enabled: true},
		Project: schema.Project{Name: "p"},
		Services: schema.OrderedMapOf(map[string]schema.Service{
			"db": {Port: 54322, Hostname: "db.test", Direct: true},
		}),
	}
	changes := []Change{{Kind: KindServiceDirectChange, Service: "db"}}
	require.NoError(t, ApplyLive(context.Background(), tr, "p", changes, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil))
	assert.Equal(t, 0, countCalls(t, log, ""), "a direct-only change must not exec anything in-guest")
	assert.False(t, logContains(t, log, "flush chain inet devm_filter svc_ingress"))
}

// TestApplyLive_NoDirectChange_DoesNotTouchSvcIngress ensures unrelated
// change kinds also never touch the (retired) svc_ingress chain.
func TestApplyLive_NoDirectChange_DoesNotTouchSvcIngress(t *testing.T) {
	dir := t.TempDir()
	tr, log := fakeTartForApplyLive(t, dir)
	cfg := schema.Config{Docker: &schema.DockerConfig{Enabled: true}}
	err := ApplyLive(context.Background(), tr, "x", []Change{
		{Kind: KindImageChange},
	}, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
	require.NoError(t, err)
	assert.False(t, logContains(t, log, "flush chain inet devm_filter svc_ingress"))
}

// TestApplyLive_DispatchesKindNetworkAddToSetAllowlist pins the batching
// contract: any number of KindNetworkAdd/KindNetworkRemove entries in
// one ApplyLive call dispatch a SINGLE SetAllowlist call, carrying the
// whole new cfg, from which the daemon derives the full allowlist — NOT
// a delta summed from the individual Change.New values. The
// PolicyAuthority's Set API takes the whole list atomically.
func TestApplyLive_DispatchesKindNetworkAddToSetAllowlist(t *testing.T) {
	dir := t.TempDir()
	tr, _ := fakeTartForApplyLive(t, dir)
	fakeClient := &fakeAllowlistSetter{}

	cfg := schema.Config{
		Project: schema.Project{Name: "p"},
		Network: schema.Network{Allow: []schema.AllowEntry{
			{Host: "x.com"},
			{Host: "y.com"},
		}},
	}

	changes := []Change{
		{Kind: KindNetworkAdd, Key: "x.com", New: "x.com"},
		{Kind: KindNetworkAdd, Key: "y.com", New: "y.com"},
	}

	err := ApplyLive(context.Background(), tr, "p-vm", changes, cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, fakeClient, nil)
	require.NoError(t, err)

	require.Len(t, fakeClient.calls, 1, "SetAllowlist calls = %d, want 1 (batched)", len(fakeClient.calls))
	assert.Equal(t, "p-vm", fakeClient.calls[0].Name)
	assert.Equal(t, cfg, fakeClient.calls[0].Cfg)
}

// A bundle pipe or template dispatcher whose guest floods its output
// fails with the output limit's error.
func TestApplyLive_GuestOutputPastTheLimitFails(t *testing.T) {
	flood := "head -c " + strconv.Itoa(4*tart.ExecOutputLimit) + " /dev/zero >&2"
	for name, tc := range map[string]struct {
		script string
		change Change
	}{
		"bundle pipe": {"#!/bin/sh\ncat >/dev/null\n" + flood + "\n", Change{Kind: KindEnvAdd, Key: "A", New: "1"}},
		"template dispatcher": {"#!/bin/sh\ncase \"$*\" in *install-templates.sh*) " + flood + ";; esac\ncat >/dev/null\n",
			Change{Kind: KindTemplateChange, Service: "web", Detail: "/etc/foo", New: "installed"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.tmpl"), []byte("hello\n"), 0o644))
			bin := filepath.Join(dir, "fake-tart")
			require.NoError(t, os.WriteFile(bin, []byte(tc.script), 0o755))
			tr := tart.New()
			tr.Path = bin
			cfg := schema.Config{
				Project: schema.Project{Name: "p"},
				Services: schema.OrderedMapOf(map[string]schema.Service{
					"web": {Port: 80, Templates: []schema.Template{{Source: "foo.tmpl", Output: "/etc/foo"}}},
				}),
			}
			err := ApplyLive(context.Background(), tr, "p-vm", []Change{tc.change},
				cfg, nil, dir, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, nil)
			var over *tart.OutputLimitError
			require.ErrorAs(t, err, &over)
		})
	}
}

// A re-approved origin sets the origin of the checkout the baseline
// applied (its entry's label under the guest home) to the new origin,
// and runs nothing else in the guest.
func TestApplyLive_OriginChange_SetsTheCheckoutsOrigin(t *testing.T) {
	dir := t.TempDir()
	macCwd := filepath.Join(dir, "proj")
	tr, log := fakeTartForApplyLive(t, dir)
	repos := &recordingRepos{}
	before := schema.RepoConfig{Secret: "gh"}

	err := ApplyLive(context.Background(), tr, "p-vm", []Change{
		{Kind: KindOriginChange, Key: "main", Old: "https://github.com/acme/proj.git", New: "https://gitlab.example.com/acme/proj.git", RepoBefore: &before},
	}, schema.Config{Project: schema.Project{Name: "p"}}, nil, macCwd, dir, nil, nil, nil, nil, nil, identity.Config{}, nil, repos)
	require.NoError(t, err)

	assert.Equal(t, []string{"origin proj /home/devm/proj https://gitlab.example.com/acme/proj.git"}, repos.calls)
	calls, err := os.ReadFile(log)
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(t, err)
		assert.Empty(t, strings.TrimSpace(string(calls)), "nothing else runs in the guest")
	}
}
