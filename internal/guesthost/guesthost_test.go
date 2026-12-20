package guesthost

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFor_AndProject_RoundTrip(t *testing.T) {
	assert.Equal(t, "devm-app-config", For("app-config"))
	assert.Equal(t, "app-config", Project(For("app-config")))
	assert.Equal(t, "plain", Project("plain"), "a host without the prefix is taken as the VM name itself")
}
