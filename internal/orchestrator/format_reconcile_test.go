package orchestrator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// ch is a change of kind, shown as summary.
func ch(kind, summary string) *hostv1.ReconcileChange {
	return &hostv1.ReconcileChange{Kind: kind, Summary: summary}
}

var (
	running  = hostv1.SandboxState_SANDBOX_STATE_RUNNING
	stopped  = hostv1.SandboxState_SANDBOX_STATE_STOPPED
	teardown = hostv1.RecreateReason_RECREATE_REASON_TEARDOWN.Enum()
	restart  = hostv1.RecreateReason_RECREATE_REASON_RESTART.Enum()
	oneSess  = []*hostv1.GuestSession{{Pid: 27, Comm: "bash", Tty: "pts/1", User: "agent"}}
)

func TestFormatReconcileText_LiveOnly(t *testing.T) {
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState: running,
		Applied:      []*hostv1.ReconcileChange{ch("port_add", "+ port 8080 (api)")},
	})
	assert.Equal(t, "Applied 1 live change(s):\n  + port 8080 (api)\n\n", out)
}

func TestFormatReconcileText_RecreatePending(t *testing.T) {
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState:     running,
		Applied:          []*hostv1.ReconcileChange{ch("port_add", "+ port 8080 (api)")},
		RecreateRequired: []*hostv1.ReconcileChange{ch("image_change", "~ base image")},
		RecreateReason:   teardown,
		Sessions:         oneSess,
	})
	assert.Contains(t, out, "Applied 1 live change")
	assert.Contains(t, out, "1 change(s) require recreate:\n  ~ base image\n")
	assert.Contains(t, out, "Teardown + recreate sandbox?")
	assert.Contains(t, out, "On approval reconcile deletes the VM and starts a fresh one")
	assert.Contains(t, out, "everything on its disk outside its repos and volumes")
	assert.NotContains(t, out, "volume data", "repos and volumes are disk images on the Mac that survive teardown")
	assert.Contains(t, out, "Will hang up 1 active session")
	assert.NotContains(t, out, "require restart")
}

func TestFormatReconcileText_RestartPending(t *testing.T) {
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState:    running,
		RestartRequired: []*hostv1.ReconcileChange{ch("memory_change", "~ memory: 4G → 8G")},
		RecreateReason:  restart,
		Sessions:        oneSess,
	})
	assert.Contains(t, out, "1 change(s) require restart:\n  ~ memory: 4G → 8G\n")
	assert.Contains(t, out, "Restart sandbox? On approval reconcile stops it and starts it again.")
	assert.Contains(t, out, "Will hang up 1 active session")
	assert.NotContains(t, out, "require recreate")
	assert.NotContains(t, out, "Teardown")
}

// Approval runs the recreate, which applies the restart changes too:
// the restart section does not promise no teardown, and the sessions
// both sections cover are warned about once.
func TestFormatReconcileText_RestartAndRecreatePending(t *testing.T) {
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState:     running,
		RestartRequired:  []*hostv1.ReconcileChange{ch("memory_change", "~ memory: 4G → 8G")},
		RecreateRequired: []*hostv1.ReconcileChange{ch("image_change", "~ base image")},
		RecreateReason:   teardown,
		Sessions:         oneSess,
	})
	assert.Contains(t, out, "1 change(s) require restart")
	assert.Contains(t, out, "1 change(s) require recreate")
	assert.Contains(t, out, "Applied by the recreate below.")
	assert.NotContains(t, out, "No teardown, no data loss")
	assert.Equal(t, 1, strings.Count(out, "Will hang up 1 active session"))
}

func TestFormatReconcileText_IronProxy(t *testing.T) {
	r := &hostv1.ReconcileProjectResponse{
		SandboxState:     running,
		AppliedIronProxy: []*hostv1.ReconcileChange{ch("network_add", "+ network.allow: x.com")},
	}
	out := FormatReconcileText("myproj", r)
	assert.Contains(t, out, "Applied 1 network egress change(s):\n  + network.allow: x.com\n")
	assert.NotContains(t, out, "was not running")

	r.IronProxyRevived = true
	assert.Contains(t, FormatReconcileText("myproj", r), "iron-proxy for myproj was not running — respawned with new config")
}

func TestFormatReconcileText_Converged(t *testing.T) {
	assert.Equal(t, "Sandbox converged; no changes.\n", FormatReconcileText("p", &hostv1.ReconcileProjectResponse{SandboxState: running}))
}

// A stopped VM's pending changes are listed as applying at its next
// start; a stopped or absent VM with nothing to recreate prints the
// documented line, never a prompt.
func TestFormatReconcileText_NotRunning(t *testing.T) {
	for _, state := range []hostv1.SandboxState{stopped, hostv1.SandboxState_SANDBOX_STATE_ABSENT} {
		out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{SandboxState: state})
		assert.Equal(t, "Sandbox stopped; config changes will apply on next `devm start`.\n", out, state)
	}

	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState: stopped,
		Pending:      []*hostv1.ReconcileChange{ch("memory_change", "~ memory: 4G → 8G")},
	})
	assert.Equal(t, "Sandbox stopped; config changes will apply on next `devm start`.\n\n1 change(s) will apply on next `devm start`:\n  ~ memory: 4G → 8G\n\n", out)
}

// A stopped VM that still has its disk keeps the recreate prompt for a
// teardown change, and does not claim it applies on the next start.
func TestFormatReconcileText_StoppedVMTeardownChange_Prompts(t *testing.T) {
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState:     stopped,
		Pending:          []*hostv1.ReconcileChange{ch("memory_change", "~ memory: 4G → 8G")},
		RecreateRequired: []*hostv1.ReconcileChange{ch("docker_enabled_change", "~ docker")},
		RecreateReason:   teardown,
	})
	assert.True(t, strings.HasPrefix(out, "Sandbox stopped.\n"), out)
	assert.NotContains(t, out, "config changes will apply on next `devm start`.")
	assert.Contains(t, out, "1 change(s) will apply on next `devm start`:")
	assert.Contains(t, out, "1 change(s) require recreate:\n  ~ docker")
	assert.Contains(t, out, "Teardown + recreate sandbox?")
}

func TestFormatReconcileText_SoftnetDrift(t *testing.T) {
	drift := &hostv1.SoftnetDrift{Message: "softnet(p): drifted"}
	assert.Equal(t, "Sandbox converged; no changes.\n\nsoftnet(p): drifted\n",
		FormatReconcileText("p", &hostv1.ReconcileProjectResponse{SandboxState: running, SoftnetDrift: drift}))
	out := FormatReconcileText("p", &hostv1.ReconcileProjectResponse{
		SandboxState: running,
		Applied:      []*hostv1.ReconcileChange{ch("port_add", "+ port 8080 (api)")},
		SoftnetDrift: drift,
	})
	assert.True(t, strings.HasSuffix(out, "\nsoftnet(p): drifted\n"), out)
}

func TestFormatReconcileJSON(t *testing.T) {
	js := FormatReconcileJSON(&hostv1.ReconcileProjectResponse{
		SandboxState:     running,
		Applied:          []*hostv1.ReconcileChange{{Kind: "port_add", Service: proto.String("api"), New: proto.String("8080"), Summary: "+ port 8080 (api)"}},
		RestartRequired:  []*hostv1.ReconcileChange{ch("memory_change", "~ memory")},
		RecreateRequired: []*hostv1.ReconcileChange{ch("image_change", "~ base image")},
		RecreateReason:   teardown,
		Sessions:         oneSess,
	})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	assert.Equal(t, true, parsed["rendered"])
	assert.Equal(t, "running", parsed["sandbox_state"])
	assert.Equal(t, "needs_approval", parsed["next_action"])
	assert.Equal(t, []any{map[string]any{"kind": "port_add", "service": "api", "new": "8080"}}, parsed["applied"])
	for key, kind := range map[string]string{"restart_required": "memory_change", "recreate_required": "image_change"} {
		set := parsed[key].(map[string]any)
		assert.Equal(t, []any{map[string]any{"kind": kind}}, set["changes"], key)
		assert.Equal(t, []any{map[string]any{"pid": float64(27), "tty": "pts/1", "comm": "bash", "user": "agent"}}, set["sessions"], key)
	}
	assert.NotContains(t, parsed, "pending")
	assert.NotContains(t, parsed, "softnet_drift")
}

func TestFormatReconcileJSON_PendingAndDrift(t *testing.T) {
	js := FormatReconcileJSON(&hostv1.ReconcileProjectResponse{
		SandboxState: stopped,
		Pending:      []*hostv1.ReconcileChange{ch("bundle_refresh", "~ bundle")},
		SoftnetDrift: &hostv1.SoftnetDrift{LocalSha: "aaaa", RemoteSha: proto.String("bbbb"), Message: "m"},
	})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	assert.Equal(t, []any{map[string]any{"kind": "bundle_refresh"}}, parsed["pending"])
	assert.Equal(t, "start_required", parsed["next_action"])
	assert.Equal(t, map[string]any{"local_sha": "aaaa", "remote_sha": "bbbb", "message": "m"}, parsed["softnet_drift"])
}

func TestReconcileNextAction(t *testing.T) {
	for want, r := range map[NextAction]*hostv1.ReconcileProjectResponse{
		NextNeedsApproval: {SandboxState: running, Applied: []*hostv1.ReconcileChange{ch("x", "x")}, RecreateReason: restart},
		NextApplied:       {SandboxState: running, AppliedIronProxy: []*hostv1.ReconcileChange{ch("x", "x")}},
		NextStartRequired: {SandboxState: stopped, Pending: []*hostv1.ReconcileChange{ch("x", "x")}},
		NextNothingToDo:   {SandboxState: hostv1.SandboxState_SANDBOX_STATE_ABSENT},
	} {
		assert.Equal(t, want, ReconcileNextAction(r))
	}
}
