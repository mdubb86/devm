package main

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/reconcile"
)

// reconcileChange is c as the daemon reports it, described by summary.
func reconcileChange(c reconcile.Change, summary func(reconcile.Change) string) *hostv1.ReconcileChange {
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	return &hostv1.ReconcileChange{
		Kind: c.Kind.Name(), Service: opt(c.Service), Key: opt(c.Key), Old: opt(c.Old), New: opt(c.New),
		Summary: summary(c),
	}
}

func liveChanges(cs ...reconcile.Change) []*hostv1.ReconcileChange {
	var out []*hostv1.ReconcileChange
	for _, c := range cs {
		out = append(out, reconcileChange(c, reconcile.Change.Summary))
	}
	return out
}

func egressChanges(cs ...reconcile.Change) []*hostv1.ReconcileChange {
	var out []*hostv1.ReconcileChange
	for _, c := range cs {
		out = append(out, reconcileChange(c, reconcile.Change.EgressSummary))
	}
	return out
}

// goldenReconciles are daemon answers for project p; testdata/reconcile/
// pins what `devm reconcile` prints for each.
func goldenReconciles() map[string]*hostv1.ReconcileProjectResponse {
	running, stopped := hostv1.SandboxState_SANDBOX_STATE_RUNNING, hostv1.SandboxState_SANDBOX_STATE_STOPPED
	origin := reconcile.Change{Kind: reconcile.KindOriginChange, Key: "main", New: "https://gitlab.example.com/a/p.git"}
	memory := reconcile.Change{Kind: reconcile.KindMemoryChange, Old: "4G", New: "8G"}
	docker := reconcile.Change{Kind: reconcile.KindDockerEnabledChange}
	return map[string]*hostv1.ReconcileProjectResponse{
		"running": {
			SandboxState: running,
			Applied: append(liveChanges(
				reconcile.Change{Kind: reconcile.KindEnvChange, Key: "FOO", Old: "a", New: "b"},
				origin,
			), &hostv1.ReconcileChange{
				Kind:    "ssh_endpoint_healed",
				Old:     proto.String("127.42.0.2"),
				New:     proto.String("127.42.0.3"),
				Summary: "~ ssh endpoint healed: 127.42.0.2:22 was answered by a foreign host key, project moved to 127.42.0.3",
			}),
			AppliedIronProxy: egressChanges(origin, reconcile.Change{Kind: reconcile.KindSecretChange, Key: "tok"}, reconcile.Change{Kind: reconcile.KindIronProxyDown}),
			IronProxyRevived: true,
			RestartRequired:  liveChanges(memory),
			RecreateRequired: liveChanges(docker),
			RecreateReason:   teardownReason.Enum(),
			Sessions: []*hostv1.GuestSession{
				{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"},
				{Pid: 77, Comm: "claude", Tty: "pts/1", User: "devm"},
			},
			SoftnetDrift: &hostv1.SoftnetDrift{
				LocalSha: "aaaaaaaaaaaaaaaa",
				Message:  "softnet(p): subprocess is running an older contract (sha=unreachable, build=aaaaaaaaaaaa).\nRestart the VM to pick up the current code:\n    cd /Users/me/p && devm stop && devm start",
			},
		},
		"restart": {
			SandboxState:    running,
			RestartRequired: liveChanges(memory),
			RecreateReason:  restartReason.Enum(),
			Sessions:        []*hostv1.GuestSession{{Pid: 42, Comm: "bash", Tty: "pts/0", User: "devm"}},
		},
		"stopped-teardown": {
			SandboxState: stopped,
			Pending: liveChanges(
				reconcile.Change{Kind: reconcile.KindEnvAdd, Service: "web", Key: "K", New: "v"},
				reconcile.Change{Kind: reconcile.KindPackageAdd, Key: "jq"},
			),
			RecreateRequired: liveChanges(docker),
			RecreateReason:   teardownReason.Enum(),
		},
		"stopped-pending": {
			SandboxState: stopped,
			Pending: liveChanges(memory, reconcile.Change{Kind: reconcile.KindSecretChange, Key: "tok"},
				reconcile.Change{Kind: reconcile.KindTemplateChange, Service: "web", Old: "w", New: "x", Detail: "/etc/x.conf"}),
		},
		"converged": {SandboxState: running},
		"absent":    {SandboxState: hostv1.SandboxState_SANDBOX_STATE_ABSENT},
		"applied": {
			SandboxState: running,
			Applied: liveChanges(
				reconcile.Change{Kind: reconcile.KindPortAdd, Service: "web", New: "8080"},
				reconcile.Change{Kind: reconcile.KindTemplateChange, Service: "web", New: "x", Detail: "/etc/x.conf"},
			),
		},
		"applied-template-removed": {
			SandboxState: running,
			Applied: liveChanges(
				reconcile.Change{Kind: reconcile.KindTemplateChange, Service: "web", Old: "x", Detail: "/etc/x.conf"},
			),
		},
	}
}

// captureStdout redirects os.Stdout for the duration of fn and returns
// everything written to it.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = orig })
	done := make(chan []byte)
	go func() {
		out, _ := io.ReadAll(r)
		done <- out
	}()

	fn()

	require.NoError(t, w.Close())
	os.Stdout = orig
	return string(<-done)
}

// runReconcileOutput runs `devm reconcile` with args against the
// daemon answer res, approving any recreate it offers, and returns what
// it printed.
func runReconcileOutput(t *testing.T, res *hostv1.ReconcileProjectResponse, args ...string) string {
	t.Helper()
	stubReconcile(t, res)
	captureRunStop(t)
	require.NoError(t, reconcileCmd.ParseFlags(append([]string{"--yes"}, args...)))
	return captureStdout(t, func() {
		require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
	})
}

// `devm reconcile --json` prints, byte for byte, its golden.
func TestReconcileCLI_JSONUnchanged(t *testing.T) {
	for name, res := range goldenReconciles() {
		t.Run(name, func(t *testing.T) {
			assertGolden(t, runReconcileOutput(t, res, "--json"), "reconcile", name+".json")
		})
	}
}

// `devm reconcile` prints, byte for byte, its golden.
func TestReconcileCLI_TextUnchanged(t *testing.T) {
	for name, res := range goldenReconciles() {
		t.Run(name, func(t *testing.T) {
			assertGolden(t, runReconcileOutput(t, res), "reconcile", name+".txt")
		})
	}
}

// The daemon reconciles the approved config, so a working copy that no
// longer parses does not stop `devm reconcile`; only its project.name
// is read, to find the project.
func TestReconcile_UnparseableWorkingCopyStillReconciles(t *testing.T) {
	stubReconcileIn(t, "project:\n  name: p\nservices: 42\n", &hostv1.ReconcileProjectResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING})
	var asked *LocalProject
	runReconcileFn = func(_ context.Context, _ identity.Config, project LocalProject) (*hostv1.ReconcileProjectResponse, error) {
		asked = &project
		return &hostv1.ReconcileProjectResponse{SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING}, nil
	}
	require.NoError(t, reconcileCmd.ParseFlags(nil))

	out := captureStdout(t, func() {
		require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
	})

	require.NotNil(t, asked, "the daemon was asked to reconcile")
	assert.Equal(t, "p", asked.Name)
	assert.Equal(t, "Sandbox converged; no changes.\n", out)
}

// The daemon's warnings go to stderr, with what the guest wrote shown,
// not acted on.
func TestReconcileCmd_PrintsTheDaemonsWarnings(t *testing.T) {
	stubReconcile(t, &hostv1.ReconcileProjectResponse{
		SandboxState: hostv1.SandboxState_SANDBOX_STATE_RUNNING,
		Warnings:     []string{"snapshot \"x\" orphaned", "guest wrote \x1b[2J"},
	})
	require.NoError(t, reconcileCmd.ParseFlags(nil))
	var errOut string
	captureStdout(t, func() {
		errOut = captureStderr(t, func() {
			require.NoError(t, reconcileCmd.RunE(reconcileCmd, nil))
		})
	})
	assert.Contains(t, errOut, "warning: snapshot \"x\" orphaned\n")
	assert.NotContains(t, errOut, "\x1b")
}
