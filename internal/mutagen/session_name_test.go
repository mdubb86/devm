package mutagen

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSessionName_Format(t *testing.T) {
	assert.Equal(t, "devm-myproj-backend", SessionName("myproj", "backend"))
}
