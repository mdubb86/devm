package route

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
)

// TestNewErrorLog_WritesErrorRecordToStore pins that the ErrorLog
// wired onto http.Server (panic-serving traces, TLS handshake errors)
// reaches the daemon's log store as an ERROR record tagged with the
// scope and carrying the project — through the slog default in force when the line is written,
// so a logger built before the store is installed still reaches it.
func TestNewErrorLog_WritesErrorRecordToStore(t *testing.T) {
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	lg := NewErrorLog("http everstone", "everstone")
	var buf bytes.Buffer
	daemonlog.Install(&buf, "daemon")
	lg.Println("simulated panic-serving trace")

	got := buf.String()
	require.Equal(t, 1, strings.Count(got, "\n"), "got %q", got)
	rec, err := logstore.ParseRecord([]byte(strings.TrimSuffix(got, "\n")))
	require.NoError(t, err)
	assert.Equal(t, "ERROR", rec.Level)
	assert.Equal(t, "route: proxy(http everstone): simulated panic-serving trace", rec.Msg)
	assert.Equal(t, "everstone", rec.Project)
}

// A server that serves no one project (the LAN proxy) logs records with
// no project key.
func TestNewErrorLog_NoProject(t *testing.T) {
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	var buf bytes.Buffer
	daemonlog.Install(&buf, "daemon")
	NewErrorLog("lan", "").Println("simulated handshake error")

	got := strings.TrimSuffix(buf.String(), "\n")
	rec, err := logstore.ParseRecord([]byte(got))
	require.NoError(t, err)
	assert.Equal(t, "route: proxy(lan): simulated handshake error", rec.Msg)
	assert.NotContains(t, got, `"project"`)
}
