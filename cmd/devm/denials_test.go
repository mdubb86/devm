package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// `devm denials --json` prints each denial's fields by their own names,
// with counts as numbers and times as RFC 3339, and no denials as [].
func TestDenialsAsJSON_Shape(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out, err := json.Marshal(denialsAsJSON([]*hostv1.Denial{{
		Host: "example.com", Path: "/a", Method: "GET", Count: 2,
		FirstSeen: timestamppb.New(first), LastSeen: timestamppb.New(first.Add(time.Minute)),
	}}))
	require.NoError(t, err)
	assert.JSONEq(t, `[{"host":"example.com","path":"/a","method":"GET","count":2,
		"first_seen":"2026-12-01T00:00:00Z","last_seen":"2026-12-01T00:01:00Z"}]`, string(out))

	out, err = json.Marshal(denialsAsJSON(nil))
	require.NoError(t, err)
	assert.Equal(t, "[]", string(out))
}
