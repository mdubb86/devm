package projectname

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheckName(t *testing.T) {
	for _, v := range []string{"web", "web-api", "Foo9", strings.Repeat("a", 63)} {
		assert.NoError(t, CheckName(v), "%q", v)
	}
	for _, v := range []string{"", "web-", "-web", "a_b", "a.b", "a b", "a/b", "a:b", strings.Repeat("a", 64)} {
		assert.Error(t, CheckName(v), "%q", v)
	}
}
