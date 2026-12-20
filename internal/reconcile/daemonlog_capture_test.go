package reconcile

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
)

// captureRecords makes the daemon's JSON handler, writing to a buffer,
// the slog default for the rest of the test, and returns what the
// buffer holds decoded.
func captureRecords(t *testing.T) func() []logstore.Record {
	t.Helper()
	prev, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	var buf bytes.Buffer
	daemonlog.Install(&buf, daemonlog.SourceDaemon)
	return func() []logstore.Record {
		t.Helper()
		var recs []logstore.Record
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			r, err := logstore.ParseRecord([]byte(line))
			require.NoError(t, err, line)
			recs = append(recs, r)
		}
		return recs
	}
}
