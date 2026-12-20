package orchestrator

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Without a project the line says why: no devm.yaml, or the reason a
// project that has one was skipped.
func TestFormatStatusText_SaysWhyProjectSectionsAreSkipped(t *testing.T) {
	out := FormatStatusText(StatusResult{})
	assert.True(t, strings.HasSuffix(out, "\n(no devm.yaml in cwd — project sections skipped)\n"), out)

	out = FormatStatusText(StatusResult{ProjectSkipped: proto.String("the devm daemon is not running")})
	assert.True(t, strings.HasSuffix(out, "\n(the devm daemon is not running — project sections skipped)\n"), out)
	assert.NotContains(t, out, "devm.yaml")
}

func TestFormatStatusText_RunningInSync(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		Sessions: []Session{{PID: 27, Comm: "bash", TTY: "pts/1", User: "agent"}},
	})
	assert.Contains(t, out, "Sandbox: x")
	assert.Contains(t, out, "State:   running")
	assert.Contains(t, out, "pts/1: bash (PID 27, owner agent)")
}

func TestFormatStatusText_Stopped(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "stopped"})
	assert.Contains(t, out, "Sandbox stopped; config changes will apply on next `devm start`.")
	assert.NotContains(t, out, "Active sessions")
}

// TestDevmStatus_PrintsSnapshotWarningsProminently pins that
// FormatStatusText emits the "Snapshot warnings:" block with the
// per-orphan remediation line whenever StatusResult.SnapshotWarnings is
// non-empty. The whole point of this plumbing is to keep the operator
// from missing an orphan reported by `devm reconcile`.
func TestDevmStatus_PrintsSnapshotWarningsProminently(t *testing.T) {
	warn := `snapshot "pg" orphaned (no yaml entry); run 'devm snapshot clear pg' or re-add to yaml`
	out := FormatStatusText(StatusResult{
		HasProject:       true,
		Sandbox:          "x",
		State:            "running",
		SnapshotWarnings: []string{warn},
	})
	assert.Contains(t, out, "Snapshot warnings:")
	assert.Contains(t, out, `snapshot "pg" orphaned`)
	assert.Contains(t, out, "devm snapshot clear pg")
}

// TestFormatStatusText_NoSnapshotWarnings pins that the warnings block
// vanishes entirely when there's nothing to warn about — no empty header
// for projects that have never orphaned a snapshot.
func TestFormatStatusText_NoSnapshotWarnings(t *testing.T) {
	out := FormatStatusText(StatusResult{
		HasProject: true,
		Sandbox:    "x",
		State:      "running",
	})
	assert.NotContains(t, out, "Snapshot warnings:")
}

func TestFormatStatusJSON(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		Sessions:    []Session{{PID: 27, Comm: "bash", TTY: "pts/1", User: "agent"}},
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyStale, NeedsSecrets: true},
		ApproveState: &hostv1.ApproveReviewResponse{Diverged: true, ApprovedSince: approvedAt(),
			CurrentScriptSha: "sha256:new", ApprovedScriptSha: "sha256:old"},
	})
	var parsed map[string]any
	assert.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	assert.Equal(t, "x", proj["sandbox"])
	assert.Equal(t, "running", proj["state"])
	approveState := proj["approve_state"].(map[string]any)
	assert.Equal(t, []any{"devm.sh"}, approveState["changed_files"])
	// Global health block emits both true and false bools explicitly —
	// no omitempty swallowing the false case.
	health := parsed["health"].(map[string]any)
	assert.Contains(t, health, "ca_trusted")
	assert.Contains(t, health, "dns_healthy")
	assert.Contains(t, health, "proxy_healthy")
	ironProxy := proj["iron_proxy"].(map[string]any)
	assert.Equal(t, "stale", ironProxy["status"])
	assert.Equal(t, true, ironProxy["needs_secrets"])
}

func TestFormatStatusJSON_IronProxyNilOmitted(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running"})
	var parsed map[string]any
	assert.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	assert.NotContains(t, proj, "iron_proxy")
}

func TestFormatStatusJSON_SoftnetDrift_PresentWhenSet(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		SoftnetDrift: &wire.SoftnetDriftInfo{LocalSHA: "aaaa", RemoteSHA: "bbbb", Message: "softnet(sewtrue): drifted"}})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	d := parsed["project"].(map[string]any)["softnet_drift"].(map[string]any)
	assert.Equal(t, "aaaa", d["local_sha"])
	assert.Equal(t, "bbbb", d["remote_sha"])
	assert.Equal(t, "softnet(sewtrue): drifted", d["message"])
}

// The egress policy keeps its `devm status --json` shape: policy, and
// the window's expiry as an RFC 3339 time only while one is open.
func TestFormatStatusJSON_Egress(t *testing.T) {
	expires := time.Date(2026, 12, 1, 0, 5, 0, 0, time.UTC)
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		Egress: &hostv1.EgressStatusResponse{Policy: "passthrough", PassthroughExpiresAt: timestamppb.New(expires)}})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	eg := parsed["project"].(map[string]any)["egress"].(map[string]any)
	assert.Equal(t, map[string]any{"policy": "passthrough", "passthrough_expires_at": "2026-12-01T00:05:00Z"}, eg)

	js = FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		Egress: &hostv1.EgressStatusResponse{Policy: "restricted"}})
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	eg = parsed["project"].(map[string]any)["egress"].(map[string]any)
	assert.Equal(t, map[string]any{"policy": "restricted"}, eg)

	js = FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "stopped"})
	assert.NotContains(t, js, `"egress"`)
}

func TestFormatStatusJSON_SoftnetDrift_OmittedWhenNil(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running"})
	assert.NotContains(t, js, "softnet_drift")
}

// TestFormatStatusJSON_MutagenHealth_StructuredPerSession proves the
// single-project `devm status --json` output carries the same
// structured mutagen_health object /status/all does: state, sessions
// (per-label state/reason/conflicts), and hint.
func TestFormatStatusJSON_MutagenHealth_StructuredPerSession(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		MutagenHealth: &wire.MutagenStatusJSON{
			State: wire.MutagenDegraded,
			Sessions: map[string]wire.MutagenSessionHealthJSON{
				"config-sync": {State: wire.MutagenOK},
				"code":        {State: wire.MutagenDegraded, Reason: "conflicts", Conflicts: 3},
			},
			Hint: "run `mutagen sync list devm-pieceworks-code` to review",
		},
	})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	mh := proj["mutagen_health"].(map[string]any)
	assert.Equal(t, "degraded", mh["state"])
	assert.Equal(t, "run `mutagen sync list devm-pieceworks-code` to review", mh["hint"])
	sessions := mh["sessions"].(map[string]any)
	ok := sessions["config-sync"].(map[string]any)
	assert.Equal(t, "ok", ok["state"])
	assert.NotContains(t, ok, "reason")
	assert.NotContains(t, ok, "conflicts")
	code := sessions["code"].(map[string]any)
	assert.Equal(t, "degraded", code["state"])
	assert.Equal(t, "conflicts", code["reason"])
	assert.Equal(t, float64(3), code["conflicts"])
}

// TestFormatStatusJSON_MutagenHealth_OmittedWhenNil proves the whole
// field omits from the JSON output when no verdict has been recorded,
// matching the omitempty behavior of the other optional health fields.
func TestFormatStatusJSON_MutagenHealth_OmittedWhenNil(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running"})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	assert.NotContains(t, proj, "mutagen_health")
}

// TestFormatStatus_NoSubLineForNilHealth proves a project whose daemon
// has never recorded a MutagenHealth verdict (pointer nil) emits no
// mutagen sub-line at all — the sub-line is a verdict, and we never
// claim one we don't have.
func TestFormatStatus_NoSubLineForNilHealth(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
	})
	assert.NotContains(t, out, "mutagen:")
}

// TestFormatStatus_NoSubLineWhenOK proves an OK aggregate renders no
// sub-line — only degraded/dead surfaces draw the operator's eye.
func TestFormatStatus_NoSubLineWhenOK(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		MutagenHealth: &wire.MutagenStatusJSON{
			State: wire.MutagenOK,
			Sessions: map[string]wire.MutagenSessionHealthJSON{
				"config-sync": {State: wire.MutagenOK},
				"code":        {State: wire.MutagenOK},
			},
		},
	})
	assert.NotContains(t, out, "mutagen:")
}

// TestFormatStatus_DegradedSubLine_ListsSession pins the spec's shape
// for a single-session degraded surface: `(label: N conflicts)` as the
// parenthetical and the mutagen-sync-list hint pointing at that session.
func TestFormatStatus_DegradedSubLine_ListsSession(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "pieceworks", State: "running",
		MutagenHealth: &wire.MutagenStatusJSON{
			State: wire.MutagenDegraded,
			Sessions: map[string]wire.MutagenSessionHealthJSON{
				"config-sync": {State: wire.MutagenOK},
				"code":        {State: wire.MutagenDegraded, Reason: "conflicts", Conflicts: 3},
			},
			Hint: "run `mutagen sync list devm-pieceworks-code` to review",
		},
	})
	assert.Contains(t, out,
		"  mutagen: degraded (code: 3 conflicts) — run `mutagen sync list devm-pieceworks-code` to review\n")
}

// TestFormatStatus_DeadSubLine_ListsAllNotOKSessionsSorted_ConfigSyncFirst
// pins the spec's deterministic parenthetical: every not-OK session
// listed, config-sync ordered first, the rest alphabetical; each
// entry's cause formatted per spec (session missing / reason verbatim).
func TestFormatStatus_DeadSubLine_ListsAllNotOKSessionsSorted_ConfigSyncFirst(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "pieceworks", State: "running",
		MutagenHealth: &wire.MutagenStatusJSON{
			State: wire.MutagenDead,
			Sessions: map[string]wire.MutagenSessionHealthJSON{
				"code":        {State: wire.MutagenDead, Reason: "Disconnected"},
				"config-sync": {State: wire.MutagenDead, Reason: "missing"},
			},
			Hint: "run `devm start` to recreate",
		},
	})
	assert.Contains(t, out,
		"  mutagen: dead (config-sync: session missing; code: Disconnected) — run `devm start` to recreate\n")
}

// A session an older devm made without labels is named as such, with
// the restart that relabels it.
func TestFormatStatus_UnlabeledSessions(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true,
		Sandbox: "pieceworks", State: "running",
		MutagenHealth: &wire.MutagenStatusJSON{
			State: wire.MutagenDegraded,
			Sessions: map[string]wire.MutagenSessionHealthJSON{
				"code": {State: wire.MutagenDegraded, Reason: wire.MutagenReasonUnlabeled},
			},
			Hint: "run `devm stop && devm start` to relabel its sessions",
		},
	})
	assert.Contains(t, out,
		"  mutagen: degraded (code: made by an older devm, without labels) — run `devm stop && devm start` to relabel its sessions\n")
}

// TestFormatStatusJSON_RebindPresentWhenSet proves the single-project
// `devm status --json` output carries the rebind report — /status/all's
// JSON already did, but /status's local `ironProxy` struct dropped it,
// leaving machine consumers unable to detect a stuck rebind.
func TestFormatStatusJSON_RebindPresentWhenSet(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{
			Status: wire.ProxyOK,
			Rebind: &wire.RebindReport{State: wire.RebindFailed, Attempts: 3, LastError: "boom"},
		},
	})
	var parsed map[string]any
	assert.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	ironProxy := proj["iron_proxy"].(map[string]any)
	rebind := ironProxy["rebind"].(map[string]any)
	assert.Equal(t, "failed", rebind["state"])
	assert.Equal(t, float64(3), rebind["attempts"])
	assert.Equal(t, "boom", rebind["last_error"])
}

// TestFormatStatusJSON_RebindOmittedWhenNil proves the rebind field is
// omitted (not emitted as null) when no rebind was attempted, matching
// the omitempty behavior of the other optional health fields.
func TestFormatStatusJSON_RebindOmittedWhenNil(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyOK},
	})
	var parsed map[string]any
	assert.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	ironProxy := proj["iron_proxy"].(map[string]any)
	assert.NotContains(t, ironProxy, "rebind")
}

// TestFormatStatusJSON_ApproveState verifies the JSON payload carries
// approve_state: {diverged, approved_since} when the daemon returned a
// verdict, and approve_state: null when it has none.
func TestFormatStatusJSON_ApproveState(t *testing.T) {
	since := "2026-08-30T20:00:00Z"
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: &hostv1.ApproveReviewResponse{Diverged: true,
			ApprovedSince: timestamppb.New(time.Date(2026, 8, 30, 20, 0, 0, 0, time.UTC))},
	})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	as := proj["approve_state"].(map[string]any)
	assert.Equal(t, true, as["diverged"])
	assert.Equal(t, since, as["approved_since"])
}

func TestFormatStatusJSON_ApproveState_NullWhenAbsent(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running"})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	assert.Contains(t, proj, "approve_state")
	assert.Nil(t, proj["approve_state"])
}

func TestFormatStatusText_ProxyUnreachable(t *testing.T) {
	res := StatusResult{HasProject: true,
		Routing: client.RoutingStatus{Proxy: "devm", ProxyReachable: false},
	}
	text := FormatStatusText(res)
	assert.Contains(t, text, "proxy: devm (unreachable)")
}

func TestFormatStatusText_NoRoutes(t *testing.T) {
	res := StatusResult{HasProject: true,
		Routing: client.RoutingStatus{Proxy: "devm", ProxyReachable: true},
	}
	text := FormatStatusText(res)
	assert.Contains(t, text, "routes:  (none)")
}

func TestFormatStatusText_WithRoutes(t *testing.T) {
	res := StatusResult{HasProject: true,
		Routing: client.RoutingStatus{
			Proxy: "devm", ProxyReachable: true,
			Routes: []client.RoutingEntry{
				{Hostname: "api.foo.test", Dial: "127.42.0.1:55432"},
				{Hostname: "app.foo.test", Dial: "127.42.0.1:53000"},
			},
		},
	}
	text := FormatStatusText(res)
	assert.Contains(t, text, "api.foo.test")
	assert.Contains(t, text, "127.42.0.1:55432")
	assert.NotContains(t, text, "resolves")
}

// TestFormatRouting_NoModeLine pins that the routing section has no
// mode line, with routes or without: every project's routes come from
// its applied config.
func TestFormatRouting_NoModeLine(t *testing.T) {
	for name, routes := range map[string][]client.RoutingEntry{
		"empty":     nil,
		"non-empty": {{Hostname: "api.foo.test", Dial: "127.42.0.1:8080", Project: "foo"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := formatRouting(client.RoutingStatus{Proxy: "devm", ProxyReachable: true, Routes: routes}, "test")
			assert.NotContains(t, out, "mode:", out)
		})
	}
}

func TestFormatStatusText_FiltersReservedRoutes(t *testing.T) {
	// All reserved route families — the `_devm.` prefix health route,
	// the files.<project>.<tld> filestash route and the
	// preview.<project>.<tld> preview route (no underscore prefix,
	// identified by exact hostname shape instead) — must be
	// hidden from the routes table; only the user-declared route
	// should render.
	res := StatusResult{HasProject: true,
		TLD: "test",
		Routing: client.RoutingStatus{
			Proxy: "devm", ProxyReachable: true,
			Routes: []client.RoutingEntry{
				{Hostname: "_devm.foo.test", Dial: "127.42.0.1:8940", Project: "foo"},
				{Hostname: "files.foo.test", Dial: "127.42.0.1:8941", Project: "foo"},
				{Hostname: "preview.foo.test", Dial: "127.42.0.1:8940", Project: "foo"},
				{Hostname: "app.foo.test", Dial: "127.42.0.1:3000", Project: "foo"},
			},
		},
	}
	text := FormatStatusText(res)
	assert.Contains(t, text, "app.foo.test")
	assert.NotContains(t, text, "preview.foo.test")
	assert.NotContains(t, text, "_devm.foo.test")
	assert.NotContains(t, text, "files.foo.test")
}

func TestFormatStatusText_Wildcard_TagsAndShowsReservedCarveOut(t *testing.T) {
	// A project declaring a single-label wildcard gets a WILDCARD
	// tag next to the wildcard row. Any daemon-reserved exact in the
	// same project that the wildcard's pattern would cover is
	// unhidden from the routes table (reserved routes are otherwise
	// filtered) and tagged "(reserved exact)" so the operator sees
	// that the specific name is still carved out and still routes
	// via exact-match-beats-wildcard. User-declared exacts covered
	// by the wildcard already render in the base table — they get
	// an "(exact under *.X)" tag so the carve-out intent is visible.
	// Project "myproj" declares a wildcard that covers the daemon-
	// reserved files.myproj.test exact, and also a user-declared exact
	// under its own pieces subdomain wildcard.
	res := StatusResult{HasProject: true,
		TLD: "test",
		Routing: client.RoutingStatus{
			Proxy: "devm", ProxyReachable: true,
			Routes: []client.RoutingEntry{
				{Hostname: "*.myproj.test", Dial: "127.42.0.1:8791", Project: "myproj"},
				{Hostname: "files.myproj.test", Dial: "127.42.0.1:8941", Project: "myproj"},
				{Hostname: "api.myproj.test", Dial: "127.42.0.1:8792", Project: "myproj"},
			},
		},
	}
	text := FormatStatusText(res)
	assert.Contains(t, text, "*.myproj.test")
	assert.Contains(t, text, "WILDCARD",
		"wildcard row must carry the WILDCARD tag")
	assert.Contains(t, text, "api.myproj.test",
		"same-project exact under the wildcard still renders")
	assert.Contains(t, text, "files.myproj.test",
		"reserved exact under a same-project wildcard must be unhidden")
	assert.Contains(t, text, "(reserved exact",
		"reserved exact under a wildcard must carry the reserved tag")
}

func TestFormatStatusText_DNSLine_SilentWhenHealthy(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "test", State: "running",
		DNSHealthy: true,
	}
	out := FormatStatusText(res)
	assert.NotContains(t, out, "dns:", "DNS line should be invisible when healthy")
}

func TestFormatStatusText_DNSLine_RedWhenUnhealthy(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "test", State: "running",
		DNSHealthy: false, DNSError: "resolving foo: timeout",
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "dns: NOT WORKING")
	assert.Contains(t, out, "resolving foo: timeout")
	assert.Contains(t, out, "devm install")
}

func TestFormatStatusText_CALine_SilentWhenTrusted(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		DNSHealthy: true, CATrusted: true, ProxyHealthy: true,
	}
	assert.NotContains(t, FormatStatusText(res), "ca:")
}

func TestFormatStatusText_CALine_RedWhenUntrusted(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		DNSHealthy: true, CATrusted: false, ProxyHealthy: true,
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "ca: NOT TRUSTED")
	assert.Contains(t, out, "devm install")
}

func TestFormatStatusText_ProxyLine_SilentWhenHealthy(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		DNSHealthy: true, CATrusted: true, ProxyHealthy: true,
	}
	assert.NotContains(t, FormatStatusText(res), "proxy: UNHEALTHY")
}

func TestFormatStatusText_ProxyLine_RedWhenDown(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		DNSHealthy: true, CATrusted: true,
		ProxyHealthy: false,
		ProxyError:   "proxy listener unhealthy for: x",
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "proxy: UNHEALTHY")
	assert.Contains(t, out, "proxy listener unhealthy for: x")
}

func TestFormatStatusText_IronProxyHealth_OK(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyOK},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "iron-proxy: ok")
}

func TestFormatStatusText_IronProxyHealth_Missing(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyMissing},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "iron-proxy: MISSING (run 'devm reconcile')")
}

// A port clash reads as down with the held address and the recovery,
// not as something reconcile fixes.
func TestFormatStatusText_IronProxyHealth_PortClash(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyMissing, PortClash: &wire.IronProxyPortClash{
			Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:54321",
		}},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "iron-proxy: DOWN — DNS listen 127.0.0.1:54321/udp is in use by another process")
	assert.Contains(t, out, "devm stop && devm start")
	assert.NotContains(t, out, "iron-proxy: MISSING (run 'devm reconcile')")
}

func TestFormatStatusText_IronProxyHealth_Stale(t *testing.T) {
	res := StatusResult{HasProject: true,
		Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyStale},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "iron-proxy: STALE (run 'devm reconcile')")
}

func TestFormatStatusText_IronProxyHealth_NilOmitsLine(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running"}
	out := FormatStatusText(res)
	assert.NotContains(t, out, "iron-proxy:")
}

func TestFormatStatusText_LANListener_NotBound(t *testing.T) {
	res := StatusResult{HasProject: true,
		Routing: client.RoutingStatus{Proxy: "devm", ProxyReachable: true},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "LAN listener: not bound")
}

func TestFormatStatusText_LANListener_Bound(t *testing.T) {
	res := StatusResult{HasProject: true,
		Routing: client.RoutingStatus{
			Proxy: "devm", ProxyReachable: true,
			Routes: []client.RoutingEntry{
				{Hostname: "api.foo.test", Dial: "127.42.0.1:8080"},
			},
			LANExposedCount: 3,
		},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "LAN listener: bound on 0.0.0.0:42000 (3 hostnames exposed)")
	assert.NotContains(t, out, "not bound")
}

func TestFormatStatusText_ApproveGate_Diverged(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: &hostv1.ApproveReviewResponse{Diverged: true, ApprovedSince: approvedAt(),
			CurrentDevmSha: "sha256:new", ApprovedDevmSha: "sha256:old",
			CurrentMeScriptSha: "sha256:x", ApprovedMeScriptSha: "absent"},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "devm.yaml, devm.me.sh changed since the last approval")
	assert.Contains(t, out, "devm approve")
	assert.NotContains(t, out, "menu bar")
}

func TestFormatStatusText_ApproveGate_NothingApproved(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: &hostv1.ApproveReviewResponse{Diverged: true},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "nothing approved yet")
	assert.Contains(t, out, "devm approve")
}

// approvedAt is when the approvals the tests show were recorded.
func approvedAt() *timestamppb.Timestamp {
	return timestamppb.New(time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC))
}

func TestFormatStatusText_ApproveGate_UpToDate(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: &hostv1.ApproveReviewResponse{Diverged: false},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "Approve gate: up to date.")
}

// TestFormatStatusText_ApproveGate_SilentWhenNil verifies the
// approve-gate line is omitted entirely — not rendered as an error —
// when there is neither a verdict nor a failure: no review was asked
// for.
func TestFormatStatusText_ApproveGate_SilentWhenNil(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running"}
	out := FormatStatusText(res)
	assert.NotContains(t, out, "Approve gate")
}

func TestFormatStatusText_SoftnetDrift_PrintsMessage(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running",
		SoftnetDrift: &wire.SoftnetDriftInfo{
			LocalSHA: "aaaa", RemoteSHA: "bbbb",
			Message: "softnet(sewtrue): subprocess is running an older contract (sha=bbbb, build=aaaa).\nRestart the VM to pick up the current code:\n    cd /workspace/sewtrue && devm stop && devm start",
		},
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "softnet(sewtrue)")
	assert.Contains(t, out, "devm stop && devm start")
}

func TestFormatStatusText_SoftnetDrift_SilentWhenNil(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running"}
	assert.NotContains(t, FormatStatusText(res), "softnet(")
}

func TestFormatStatusText_ApproveGate_CheckFailed(t *testing.T) {
	res := StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveError: "dial daemon: connection refused",
	}
	out := FormatStatusText(res)
	assert.Contains(t, out, "Approve gate: check failed: dial daemon: connection refused")
}

func TestFormatDaemonStatus_MismatchColor(t *testing.T) {
	d := DaemonStatus{
		Running: true, BinaryPath: "/opt/devm/bin/devm",
		Fingerprint: "abc", FingerprintMatchesCLI: false,
	}
	t.Run("plain_when_disabled", func(t *testing.T) {
		UseColor = false
		out := formatDaemonStatus(d)
		assert.Contains(t, out, "MISMATCH")
		assert.NotContains(t, out, "\x1b[")
	})
	t.Run("red_when_enabled", func(t *testing.T) {
		UseColor = true
		defer func() { UseColor = false }()
		out := formatDaemonStatus(d)
		assert.Contains(t, out, "\x1b[31m")
		assert.Contains(t, out, "\x1b[0m")
	})
}

func TestFormatStatusAllText_TableShape(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "sewtrue", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
		{Name: "everstone", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
		{Name: "ship5", VMRunning: false, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
	}
	UseColor = false
	out := FormatStatusAllText(rows)

	assert.Contains(t, out, "PROJECT")
	assert.Contains(t, out, "VM")
	assert.Contains(t, out, "IRON-PROXY")
	assert.Contains(t, out, "RECONCILE")

	assert.Regexp(t, `sewtrue\s+running\s+MISSING\s+required`, out)
	assert.Regexp(t, `everstone\s+running\s+ok\s+—`, out)
	assert.Regexp(t, `ship5\s+stopped\s+—\s+—`, out)
}

// An orphaned row (running devm VM without daemon state) renders as
// ORPHANED with a recovery footer, and never claims a proxy verdict.
func TestFormatStatusAllText_OrphanedRow(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "tracked", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
		{Name: "lost", VMRunning: true, Orphaned: true},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	assert.Regexp(t, `lost\s+ORPHANED\s+—\s+—`, out)
	assert.Contains(t, out, "no daemon state")
	assert.Contains(t, out, "`devm stop`")
}

// A port clash reads DOWN in the table, with the held address and the
// recovery in a footer note; reconcile does not fix it.
func TestFormatStatusAllText_PortClashShowsDownWithReason(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "p", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing,
			PortClash: &wire.IronProxyPortClash{Listener: "HTTPS", Proto: "tcp", Addr: "127.0.0.1:4433"}}},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	assert.Regexp(t, `p\s+running\s+DOWN\s+—`, out)
	assert.Contains(t, out, "project p's iron-proxy is DOWN — HTTPS listen 127.0.0.1:4433/tcp is in use by another process")
	assert.Contains(t, out, "`devm stop && devm start`")
}

func TestFormatStatusJSON_IronProxyPortClash(t *testing.T) {
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ProxyHealth: &wire.ProxyHealth{Status: wire.ProxyMissing,
			PortClash: &wire.IronProxyPortClash{Listener: "DNS", Proto: "udp", Addr: "127.0.0.1:54321"}}})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	clash := parsed["project"].(map[string]any)["iron_proxy"].(map[string]any)["port_clash"].(map[string]any)
	assert.Equal(t, "127.0.0.1:54321", clash["addr"])
	assert.Equal(t, "udp", clash["proto"])
}

func TestFormatStatusAllText_StaleShowsReconcileRequired(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "p", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyStale}},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	assert.Regexp(t, `p\s+running\s+STALE\s+required`, out)
}

// TestFormatStatusAllText_StuckRebindShowsUnbound proves a failed
// startup rebind is surfaced via a footer note (not by overloading the
// IRON-PROXY column), and that the IRON-PROXY column keeps showing the
// real r.Proxy.Status — iron-proxy and the rebind are different
// subsystems, and a project with healthy iron-proxy but a failed
// rebind must not read as iron-proxy itself being broken.
func TestFormatStatusAllText_StuckRebindShowsUnbound(t *testing.T) {
	rows := []wire.ProjectStatus{
		{
			Name:      "p",
			VMRunning: true,
			Proxy: wire.ProxyHealth{
				Status: wire.ProxyOK,
				Rebind: &wire.RebindReport{State: wire.RebindFailed, Attempts: 3, LastError: "boom"},
			},
		},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	// IRON-PROXY column unchanged: still "ok", still under RECONCILE "—".
	assert.Regexp(t, `p\s+running\s+ok\s+—`, out)
	// Rebind failure surfaced separately, with the real error and recovery command.
	assert.Contains(t, out, "Note: project p has proxy listeners UNBOUND — boom")
	assert.Contains(t, out, "Recovery: cd to project p's directory, then `devm stop && devm start`")
}

// TestFormatStatusAllText_IronProxyColumnUnaffectedByRebindState proves
// the IRON-PROXY column always reflects the underlying r.Proxy.Status
// verdict regardless of rebind state — MISSING/STALE still show
// "required" under RECONCILE even when a rebind also failed, and the
// column text is never clobbered with "UNBOUND".
func TestFormatStatusAllText_IronProxyColumnUnaffectedByRebindState(t *testing.T) {
	rows := []wire.ProjectStatus{
		{
			Name:      "p",
			VMRunning: true,
			Proxy: wire.ProxyHealth{
				Status: wire.ProxyMissing,
				Rebind: &wire.RebindReport{State: wire.RebindFailed, Attempts: 2, LastError: "bind :80: address in use"},
			},
		},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	// Table row: IRON-PROXY column shows MISSING, RECONCILE shows required —
	// the column is driven solely by r.Proxy.Status, never by rebind state.
	lines := strings.Split(out, "\n")
	require.Regexp(t, `^p\s+running\s+MISSING\s+required\s*$`, lines[1])
	assert.Contains(t, out, "Note: project p has proxy listeners UNBOUND — bind :80: address in use")
	assert.Contains(t, out, "Recovery: cd to project p's directory, then `devm stop && devm start`")
}

func TestFormatStatusAllText_Empty(t *testing.T) {
	UseColor = false
	out := FormatStatusAllText(nil)
	assert.Contains(t, out, "No projects")
}

func TestFormatStatusAllText_Color(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "ok-proj", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
		{Name: "bad-proj", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}},
	}
	t.Run("plain_when_disabled", func(t *testing.T) {
		UseColor = false
		out := FormatStatusAllText(rows)
		assert.NotContains(t, out, "\x1b[")
	})
	t.Run("colored_when_enabled", func(t *testing.T) {
		UseColor = true
		defer func() { UseColor = false }()
		out := FormatStatusAllText(rows)
		assert.Contains(t, out, "\x1b[32mok\x1b[0m")
		assert.Contains(t, out, "\x1b[31mMISSING\x1b[0m")
	})
}

func TestFormatStatusAllJSON(t *testing.T) {
	rows := []wire.ProjectStatus{
		{Name: "p", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK}},
	}
	out := FormatStatusAllJSON(rows)
	assert.Contains(t, out, `"name": "p"`)
	assert.Contains(t, out, `"vm_running": true`)
	assert.Contains(t, out, `"status": "ok"`)
}

func TestFormatStatusText_UnboundRebindShowsRecovery(t *testing.T) {
	ph := &wire.ProxyHealth{
		Status: wire.ProxyOK,
		Rebind: &wire.RebindReport{
			State:     wire.RebindFailed,
			Attempts:  3,
			LastError: "bind :80 on 127.42.0.1: helper: connection refused",
		},
	}
	r := StatusResult{
		HasProject:   true,
		DNSHealthy:   true,
		CATrusted:    true,
		ProxyHealthy: true,
		ProxyHealth:  ph,
		State:        "running",
	}
	out := FormatStatusText(r)
	assert.Contains(t, out, "proxy listeners: UNBOUND")
	assert.Contains(t, out, "helper: connection refused")
	assert.Contains(t, out, "Recovery: `devm stop && devm start` (from the project directory)")
}

func TestFormatStatusText_HealthyRebindNoWarning(t *testing.T) {
	ph := &wire.ProxyHealth{
		Status: wire.ProxyOK,
		Rebind: &wire.RebindReport{State: wire.RebindOK, Attempts: 1},
	}
	r := StatusResult{
		HasProject:   true,
		DNSHealthy:   true,
		CATrusted:    true,
		ProxyHealthy: true,
		ProxyHealth:  ph,
		State:        "running",
	}
	out := FormatStatusText(r)
	assert.NotContains(t, out, "UNBOUND")
	assert.NotContains(t, out, "Recovery:")
}

func TestFormatSnapshotsStatus_NoEntries_OmitsSection(t *testing.T) {
	assert.Equal(t, "", formatSnapshotsStatus(nil))
}

func TestFormatSnapshotsStatus_OneSuccessOneFail(t *testing.T) {
	out := formatSnapshotsStatus([]*hostv1.SnapshotEntryStatus{
		{Name: "pg", LatestTs: proto.String("2026-11-16T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 2400, SizeBytes: 12 << 20}, RecentFailures: proto.Int32(0)},
		{Name: "redis", LatestTs: proto.String("2026-11-15T0300-00"), Meta: &hostv1.SnapshotMeta{ExitCode: 1, DurationMs: 500}, RecentFailures: proto.Int32(0)},
	})
	assert.Equal(t, "\nsnapshots:\n"+
		"  pg    last: 2026-11-16 03:00  ok    (2.4s, 12.0 MiB)\n"+
		"  redis last: 2026-11-15 03:00  fail (exit 1)\n", out)
}

func TestFormatSnapshotsStatus_NeverRun(t *testing.T) {
	out := formatSnapshotsStatus([]*hostv1.SnapshotEntryStatus{{Name: "pg"}})
	assert.Equal(t, "\nsnapshots:\n  pg last: <never>\n", out)
}

func TestFormatSnapshotsStatus_RecentFailuresBadge(t *testing.T) {
	out := formatSnapshotsStatus([]*hostv1.SnapshotEntryStatus{
		{Name: "pg", LatestTs: proto.String("2026-11-16T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 100, SizeBytes: 42}, RecentFailures: proto.Int32(3)},
	})
	assert.Contains(t, out, "  ⚠ 3 recent failures\n")
}

// An entry the host could not read shows why on its own line; the
// other entries still show.
func TestFormatSnapshotsStatus_ReadErrors(t *testing.T) {
	out := formatSnapshotsStatus([]*hostv1.SnapshotEntryStatus{
		{Name: "a", Error: proto.String("readlink latest: denied")},
		{Name: "b", LatestTs: proto.String("2026-11-14T0300-00"), MetaError: proto.String("unmarshal meta: bad")},
		{Name: "c", LatestTs: proto.String("2026-11-13T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 150, SizeBytes: 900}, RecentFailuresError: proto.String("parse failures log line: bad")},
	})
	assert.Equal(t, "\nsnapshots:\n"+
		"  a error: readlink latest: denied\n"+
		"  b last: 2026-11-14 03:00  error: unmarshal meta: bad\n"+
		"  c last: 2026-11-13 03:00  ok    (150ms, 900 B)  (recent-failures check failed: parse failures log line: bad)\n", out)
}

// The guest's process list, shown in status, cannot drive the terminal.
func TestFormatStatusText_SessionsAreShownNotActedOn(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		Sessions: []Session{{PID: 1, TTY: "pts/0", Comm: "evil\x1b[2J", User: "devm\x07"}},
	})
	assert.Contains(t, out, `evil\x1b[2J`)
	assert.Contains(t, out, `devm\x07`)
	assert.NotContains(t, out, "\x1b[2J")
}

// approvedState is an approve review whose approval has pending
// (or nil) changes against the baseline.
func approvedState(pending *hostv1.PendingChanges) *hostv1.ApproveReviewResponse {
	return &hostv1.ApproveReviewResponse{ApprovedSince: approvedAt(), PendingChanges: pending}
}

// A running VM shows the approved changes it does not have yet, as the
// daemon counted them from the approval and the baseline.
func TestFormatStatusText_ApprovedButNotApplied(t *testing.T) {
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: approvedState(&hostv1.PendingChanges{Live: 2, Recreate: 1})})
	assert.Contains(t, out, "Pending changes (approved, not yet applied): 2 live, 1 require recreate")
	assert.Contains(t, out, "Run `devm reconcile` to apply.")

	out = FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running",
		ApproveState: approvedState(&hostv1.PendingChanges{})})
	assert.Contains(t, out, "In sync.")
	assert.NotContains(t, out, "Pending changes")
}

// Changes that could not be counted say so, with the reason shown, not
// acted on.
func TestFormatStatusText_PendingNotCounted(t *testing.T) {
	msg := "compute templates: template web/x: execute \"devm.sh\": map has no entry for key \x1b[2K"
	state := approvedState(nil)
	state.PendingError = &msg
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", ApproveState: state})
	assert.Contains(t, out, "Pending changes: could not be counted: ")
	assert.Contains(t, out, `map has no entry for key \x1b[2K`)
}

// An approved devm.yaml that does not parse is flagged next to the
// files that differ from the approval.
func TestFormatStatusText_ApprovalThatDoesNotParse(t *testing.T) {
	msg := "parse devm.yaml: yaml: line 2: did not find expected node content"
	state := approvedState(nil)
	state.Diverged = true
	state.CurrentDevmSha, state.ApprovedDevmSha = "sha256:a", "sha256:b"
	state.ApprovedConfigError = &msg
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", ApproveState: state})
	assert.Contains(t, out, "Approve gate: devm.yaml changed since the last approval")
	assert.Contains(t, out, "the approved devm.yaml does not parse, so `devm start` and `devm reconcile` refuse it: "+msg)
}

// JSON carries the counts and the parse error.
func TestFormatStatusJSON_PendingChangesAndApprovedConfigError(t *testing.T) {
	msg := "parse devm.yaml: bad"
	state := approvedState(&hostv1.PendingChanges{Live: 3, Recreate: 1})
	state.ApprovedConfigError = &msg
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running", ApproveState: state})
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj := parsed["project"].(map[string]any)
	assert.Equal(t, map[string]any{"live": 3.0, "recreate": 1.0}, proj["pending_changes"])
	assert.Equal(t, msg, proj["approve_state"].(map[string]any)["approved_config_error"])

	js = FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "running"})
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	proj = parsed["project"].(map[string]any)
	assert.Contains(t, proj, "pending_changes")
	assert.Nil(t, proj["pending_changes"], "null when not counted")
}

func TestFormatStatusTextLastStartFailed(t *testing.T) {
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(time.Minute)
	stage, errText := "provision", "apt-get exited 100"
	restarted := "daemon restarted"
	cases := []struct {
		name string
		ls   wire.LastStart
		want string
	}{
		{"failed", wire.LastStart{State: "failed", Stage: &stage, Error: &errText, StartedAt: startedAt, FinishedAt: &finishedAt},
			"last start: failed at provision: apt-get exited 100\n"},
		{"recovered", wire.LastStart{State: "failed", Stage: &stage, Error: &restarted, StartedAt: startedAt, FinishedAt: &finishedAt},
			"last start: failed at provision: daemon restarted\n"},
		{"cancelled", wire.LastStart{State: "cancelled", Stage: &stage, StartedAt: startedAt, FinishedAt: &finishedAt},
			"last start: cancelled\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ls := tc.ls
			out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "stopped", LastStart: &ls})
			assert.Contains(t, out, tc.want)
			assert.NotContains(t, out, "start: running")
		})
	}

	ok := wire.LastStart{State: "succeeded", StartedAt: startedAt, FinishedAt: &finishedAt}
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", LastStart: &ok})
	assert.NotContains(t, out, "start:")
}

func TestFormatStatusTextRunning(t *testing.T) {
	startedAt := time.Date(2026, 12, 3, 10, 4, 5, 0, time.UTC)
	stage := "provisioning"
	ls := wire.LastStart{State: "running", Stage: &stage, StartedAt: startedAt}
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", LastStart: &ls})
	assert.Contains(t, out, "start: running: provisioning (since "+startedAt.Local().Format("15:04:05")+")\n")
	assert.NotContains(t, out, "last start:")

	// Between the record and the first step there is no step yet.
	ls.Stage = nil
	out = FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", LastStart: &ls})
	assert.Contains(t, out, "start: running (since "+startedAt.Local().Format("15:04:05")+")\n")
}

func TestFormatStatusAllTextMarkers(t *testing.T) {
	stage, errText := "provision", "apt-get exited 100"
	rows := []wire.ProjectStatus{
		{Name: "booting", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK},
			LastStart: &wire.LastStart{State: "running"}},
		{Name: "broke", VMRunning: false, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing},
			LastStart: &wire.LastStart{State: "failed", Stage: &stage, Error: &errText}},
		{Name: "fine", VMRunning: true, Proxy: wire.ProxyHealth{Status: wire.ProxyOK},
			LastStart: &wire.LastStart{State: "succeeded"}},
		{Name: "halted", VMRunning: false, Proxy: wire.ProxyHealth{Status: wire.ProxyMissing},
			LastStart: &wire.LastStart{State: "cancelled"}},
	}
	UseColor = false
	out := FormatStatusAllText(rows)
	assert.Regexp(t, `booting\s+running \(starting\)\s+ok\s+—`, out)
	assert.Regexp(t, `broke\s+stopped \(start failed\)\s+—\s+—`, out)
	assert.Regexp(t, `fine\s+running\s+ok`, out)
	assert.Regexp(t, `halted\s+stopped\s+—`, out)
	assert.Equal(t, 2, strings.Count(out, "("), "only the running and failed rows carry a marker")
}

// Single-project JSON carries last_start in the same shape as
// /status/all, and omits it when no start was recorded.
func TestFormatStatusJSON_LastStart(t *testing.T) {
	stage, errText := "provision", "apt-get exited 100"
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	finishedAt := startedAt.Add(time.Minute)
	ls := wire.LastStart{State: "failed", Stage: &stage, Error: &errText, StartedAt: startedAt, FinishedAt: &finishedAt}
	js := FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "stopped", LastStart: &ls})
	var parsed map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(js), &parsed))
	assert.JSONEq(t,
		`{"state":"failed","stage":"provision","error":"apt-get exited 100","started_at":"2026-12-03T10:00:00Z","finished_at":"2026-12-03T10:01:00Z"}`,
		string(parsed["project"]["last_start"]))

	js = FormatStatusJSON(StatusResult{HasProject: true, Sandbox: "x", State: "stopped"})
	var none map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(js), &none))
	require.Contains(t, none, "project")
	assert.NotContains(t, none["project"], "last_start")
}

// A start state the formatters don't know is shown, never dropped.
func TestFormatStatusUnknownStartState(t *testing.T) {
	ls := wire.LastStart{State: "paused"}
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "stopped", LastStart: &ls})
	assert.Contains(t, out, "last start: unknown start state paused\n")

	UseColor = false
	all := FormatStatusAllText([]wire.ProjectStatus{
		{Name: "odd", Proxy: wire.ProxyHealth{Status: wire.ProxyMissing}, LastStart: &ls},
	})
	assert.Regexp(t, `odd\s+stopped \(unknown start state paused\)\s+—`, all)
}

// The snapshot outcomes are coloured exactly when UseColor is set.
func TestFormatSnapshotsStatus_Colour(t *testing.T) {
	t.Cleanup(func() { UseColor = false })
	entries := []*hostv1.SnapshotEntryStatus{
		{Name: "pg", LatestTs: proto.String("2026-11-16T0300-00"), Meta: &hostv1.SnapshotMeta{DurationMs: 100, SizeBytes: 42}, RecentFailures: proto.Int32(2)},
		{Name: "redis", LatestTs: proto.String("2026-11-15T0300-00"), Meta: &hostv1.SnapshotMeta{ExitCode: 1}, RecentFailures: proto.Int32(0)},
	}

	UseColor = true
	out := FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", Snapshots: entries})
	assert.Contains(t, out, "\x1b[32mok  \x1b[0m  (100ms, 42 B)")
	assert.Contains(t, out, "\x1b[31m⚠ 2 recent failures\x1b[0m")
	assert.Contains(t, out, "\x1b[31mfail (exit 1)\x1b[0m")

	UseColor = false
	out = FormatStatusText(StatusResult{HasProject: true, Sandbox: "x", State: "running", Snapshots: entries})
	assert.NotContains(t, out, "\x1b[")
}
