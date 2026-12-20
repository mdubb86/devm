package route

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRoutes_Apply_RejectsFilesReservedName pins the Review Focus #1
// migration signal: a project whose devm.yaml declares the reserved
// files.<project>.<tld> hostname must fail Apply loud, with an error
// naming both the reserved hostname and the fix (remove the entry).
// Anything less silent-mis-routes the user's request to their app
// AWAY from filestash.
func TestRoutes_Apply_RejectsFilesReservedName(t *testing.T) {
	r := New("test")
	err := r.Apply("myproj", []Route{
		{Hostname: "files.myproj.test", BackendHost: "127.0.0.1", BackendPort: 8080, Project: "myproj"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "files.myproj.test",
		"error must name the reserved hostname so operator knows what to remove")
	assert.Contains(t, err.Error(), "reserved",
		"error must call out that it's a reserved name")

	// User-owned domains that HAPPEN to start with 'files.' are NOT
	// reserved. Only the exact <project>.<tld> composition is.
	err = r.Apply("myproj", []Route{
		{Hostname: "files.mysite.com", BackendHost: "127.0.0.1", BackendPort: 8080, Project: "myproj"},
	})
	assert.NoError(t, err, "user-owned domains starting with files. must remain accepted")
}

// TestReservedFilestashRoute_Shape pins the (hostname, backend, port)
// triple so a rename or reorder anywhere breaks the test, not a probe.
func TestReservedFilestashRoute_Shape(t *testing.T) {
	r := ReservedFilestash("proj", "127.42.0.5", "test")
	assert.Equal(t, "files.proj.test", r.Hostname)
	assert.Equal(t, "127.42.0.5", r.BackendHost)
	assert.Equal(t, FilestashServePort, r.BackendPort)
}

// TestIsReservedFilesHostname_Exact pins the exact-match contract.
func TestIsReservedFilesHostname_Exact(t *testing.T) {
	assert.True(t, IsReservedFilesHostname("files.p.test", "p", "test"))
	assert.False(t, IsReservedFilesHostname("files.other.test", "p", "test"))
	assert.False(t, IsReservedFilesHostname("files.p.e2e.test", "p", "test"))
	assert.False(t, IsReservedFilesHostname("api.p.test", "p", "test"))
	assert.False(t, IsReservedFilesHostname("filesbogus.p.test", "p", "test"))
	assert.False(t, strings.HasPrefix("files.mysite.com", "files.p."),
		"sanity: user-owned files.mysite.com not touched")
}

func TestReservedPreviewRoute_ShapesCorrectly(t *testing.T) {
	r := ReservedPreview("sewtrue", "10.0.0.5", "e2e.test")
	if r.Hostname != "preview.sewtrue.e2e.test" {
		t.Fatalf("hostname = %q", r.Hostname)
	}
	if r.BackendHost != "10.0.0.5" {
		t.Fatalf("backend host = %q", r.BackendHost)
	}
	if r.BackendPort != DevmServePort {
		t.Fatalf("backend port = %d, want %d", r.BackendPort, DevmServePort)
	}
	if r.Project != "sewtrue" {
		t.Fatalf("project = %q", r.Project)
	}
}

func TestIsReservedPreviewHostname(t *testing.T) {
	cases := []struct {
		hostname, projectID, tld string
		want                     bool
	}{
		{"preview.sewtrue.test", "sewtrue", "test", true},
		{"preview.sewtrue.e2e.test", "sewtrue", "e2e.test", true},
		{"preview.other.test", "sewtrue", "test", false},
		{"files.sewtrue.test", "sewtrue", "test", false},
		{"preview.sewtrue.other", "sewtrue", "test", false},
		{"", "sewtrue", "test", false},
	}
	for _, c := range cases {
		got := IsReservedPreviewHostname(c.hostname, c.projectID, c.tld)
		if got != c.want {
			t.Errorf("IsReservedPreviewHostname(%q, %q, %q) = %v, want %v",
				c.hostname, c.projectID, c.tld, got, c.want)
		}
	}
}

func TestFormatReservedPreviewCollisionError_MessageHints(t *testing.T) {
	err := FormatReservedPreviewCollisionError("preview.sewtrue.test")
	msg := err.Error()
	if !strings.Contains(msg, `"preview.sewtrue.test"`) {
		t.Fatalf("err must name the colliding hostname: %q", msg)
	}
	if !strings.Contains(msg, "reserved for devm's bundled preview server") {
		t.Fatalf("err must mention the preview service: %q", msg)
	}
}

// TestRoutes_Apply_RejectsPreviewReservedName mirrors the files.* guard:
// declaring preview.<project>.<tld> must fail Apply loud.
func TestRoutes_Apply_RejectsPreviewReservedName(t *testing.T) {
	r := New("test")
	err := r.Apply("myproj", []Route{
		{Hostname: "preview.myproj.test", BackendHost: "127.0.0.1", BackendPort: 8080, Project: "myproj"},
	})
	if err == nil {
		t.Fatal("expected rejection of preview.* hostname")
	}
	if !strings.Contains(err.Error(), "reserved for devm's bundled preview server") {
		t.Fatalf("wrong error: %v", err)
	}

	if err := r.Apply("myproj", []Route{
		{Hostname: "preview.mysite.com", BackendHost: "127.0.0.1", BackendPort: 8080, Project: "myproj"},
	}); err != nil {
		t.Fatalf("user-owned preview.* domain must stay accepted: %v", err)
	}
}
