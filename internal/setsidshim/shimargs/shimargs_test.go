package shimargs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestArgs(t *testing.T) {
	assert.Equal(t,
		[]string{"--log-store", "/s", "--source", "iron-proxy", "--project", "p", "--", "/bin/x", "-a"},
		Args("/s", "iron-proxy", "p", []string{"/bin/x", "-a"}))
	assert.Equal(t,
		[]string{"--log-store", "/s", "--source", "mutagen", "--", "/bin/x"},
		Args("/s", "mutagen", "", []string{"/bin/x"}),
		"a child of no project gets no --project")
}
