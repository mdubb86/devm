package render

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRenderDevmServeUnit_ProducesSystemdService pins that the
// rendered unit file has the shape systemd expects and points at the
// devm binary path we expect inside the guest.
func TestRenderDevmServeUnit_ProducesSystemdService(t *testing.T) {
	got := string(RenderDevmServeUnit("e2e.test"))
	assert.Contains(t, got, "[Unit]")
	assert.Contains(t, got, "[Service]")
	assert.Contains(t, got, "ExecStart=/usr/local/bin/devm serve")
	assert.Contains(t, got, "Restart=always")
	assert.Contains(t, got, "RestartSec=1")
	assert.Contains(t, got, "[Install]")
	assert.Contains(t, got, "WantedBy=multi-user.target")
}

// TestRenderDevmServeUnit_Deterministic guards against accidental
// non-determinism (e.g. map iteration) creeping into a function that
// bundle fingerprinting relies on being stable across builds of the
// same source.
func TestRenderDevmServeUnit_Deterministic(t *testing.T) {
	a := RenderDevmServeUnit("e2e.test")
	b := RenderDevmServeUnit("e2e.test")
	assert.Equal(t, a, b)
}

// TestRenderDevmServeUnit_CarriesTLD pins that the identity TLD lands
// in the unit's environment for devm serve to read.
func TestRenderDevmServeUnit_CarriesTLD(t *testing.T) {
	got := string(RenderDevmServeUnit("e2e.test"))
	assert.Contains(t, got, "Environment=DEVM_TLD=e2e.test")
	assert.Contains(t, got, "ExecStart=/usr/local/bin/devm serve")
}

// TestRenderDevmServeUnit_EmptyTLDRendersEmptyEnv pins that the
// Environment line is still emitted for an empty TLD.
func TestRenderDevmServeUnit_EmptyTLDRendersEmptyEnv(t *testing.T) {
	got := string(RenderDevmServeUnit(""))
	assert.Contains(t, got, "Environment=DEVM_TLD=\n")
}

// TestRenderDevmServeUnit_RunsAsDevm pins that devm serve runs as
// the unprivileged devm user, so every bash child it dispatches for
// `devm run <target>` inherits uid 1000 and the devm $HOME. Running
// as root silently poisons /home/devm with root-owned build output
// and bypasses credentials that live under /home/devm/.m2, /.npm, etc.
func TestRenderDevmServeUnit_RunsAsDevm(t *testing.T) {
	got := string(RenderDevmServeUnit("e2e.test"))
	assert.Contains(t, got, "\nUser=devm\n")
	assert.Contains(t, got, "\nGroup=devm\n")
}
