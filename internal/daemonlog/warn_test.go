package daemonlog

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWarnf_WritesMessageWithoutStack(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	SetOutput(&buf)

	Warnf(context.Background(), "category: something happened: %s", "detail")

	out := buf.String()
	assert.Equal(t, "category: something happened: detail\n", out)
	assert.NotContains(t, out, "goroutine ", "Warnf must not append a stack trace")
}

func TestSetSplitOutput_SeparatesInfoFromProblems(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var info, problems bytes.Buffer
	SetSplitOutput(&info, &problems)

	ctx := context.Background()
	Infof(ctx, "x: progress")
	Warnf(ctx, "x: drift")
	Errorf(ctx, "x: failed")

	assert.Equal(t, "x: progress\n", info.String())
	assert.True(t, strings.HasPrefix(problems.String(), "x: drift\nx: failed\ngoroutine stack:\n"), "got %q", problems.String())
}
