package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// An error carrying the guest's stderr is printed with its control and
// escape characters shown, not acted on.
func TestPrintError_ShowsEscapes(t *testing.T) {
	var b strings.Builder
	printError(&b, errors.New("repo app: git: \x1b]0;pwned\x07 bad"))
	assert.Equal(t, `repo app: git: \x1b]0;pwned\x07 bad`+"\n", b.String())
}

// A denied request's host, path and method come from the guest.
func TestWriteDenials_ShowsEscapes(t *testing.T) {
	var b strings.Builder
	require.NoError(t, writeDenials(&b, []*hostv1.Denial{{
		Host: "evil\x1b[2J.com", Path: "/x\x07", Method: "GET\r", Count: 1, LastSeen: timestamppb.Now(),
	}}, time.Now()))
	out := b.String()
	assert.Contains(t, out, `evil\x1b[2J.com/x\x07`)
	assert.Contains(t, out, `GET\r`)
	assert.NotContains(t, out, "\x1b")
}

// A passthrough request's reason is the guest's text.
func TestPassthroughReasonLines_ShowEscapes(t *testing.T) {
	assert.Equal(t, `egress PASSTHROUGH — opened for 1m0s (guest reason: hi\x1b[31m)`,
		passthroughOpenedLine("opened", time.Minute, "hi\x1b[31m"))
	assert.Equal(t, `passthrough request DENIED (guest reason: hi\x1b[31m)`,
		passthroughDeniedLine("hi\x1b[31m"))
}
