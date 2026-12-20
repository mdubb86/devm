package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// e2e/test_mutagen_contract_14_ssh_argv_shape.py records the argv mutagen
// actually passes to MUTAGEN_SSH_PATH/ssh into this fixture; this test
// proves parseSSHArgs handles that recorded argv.
func TestParseSSHArgs_RecordedMutagenArgv(t *testing.T) {
	raw, err := os.ReadFile("../../e2e/fixtures/mutagen_ssh_argv.json")
	require.NoError(t, err)
	var fixture struct {
		Argv []string `json:"argv"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))

	vm, cmd, err := parseSSHArgs(fixture.Argv)
	require.NoError(t, err)
	assert.Equal(t, "contract14", vm)
	assert.Equal(t, []string{".mutagen/agents/0.18.1/mutagen-agent synchronizer --log-level=info"}, cmd)
}
