package operator

import (
	"context"
	"net/http"

	"github.com/mdubb86/devm/internal/daemonlog"
)

// failRequest records a relayed request's failure in the daemon error
// log, then returns it to the client with status. The CLI shows the body to
// the user; the daemon log is the only record an operator has. Used for
// daemon-side failures only: internal errors, and per-project state the
// daemon should hold but has lost. Bad client input is not logged.
func failRequest(ctx context.Context, w http.ResponseWriter, status int, route, project, msg string) {
	daemonlog.Errorf(ctx, "operator: %s for %s: %s", route, project, msg)
	http.Error(w, msg, status)
}
