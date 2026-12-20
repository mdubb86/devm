package route

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/mdubb86/devm/internal/daemonlog"
)

// NewErrorLog builds the *log.Logger for an http.Server's own errors
// (panic-serving, TLS handshake failures). Each line becomes an ERROR
// record in the daemon's log, prefixed with the given scope so a stack
// of per-project HTTP servers stays legible ("route: proxy(http
// everstone): …", "route: proxy(lan): …"), and carrying project when it
// is not empty. http.Server takes only a *log.Logger here.
func NewErrorLog(scope, project string) *log.Logger {
	return log.New(slogErrorWriter{project: project}, fmt.Sprintf("route: proxy(%s): ", scope), 0)
}

// slogErrorWriter logs each line at ERROR through the slog default as
// it stands when the line is written: proxies build their loggers
// before or after the daemon installs its store, and must reach it
// either way.
type slogErrorWriter struct{ project string }

func (w slogErrorWriter) Write(p []byte) (int, error) {
	ctx := daemonlog.WithProject(context.Background(), w.project)
	slog.Default().ErrorContext(ctx, strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

// Dispatch is the reverse-proxy mechanics every proxy front shares —
// dial the route's backend and copy the response. Each front (browser,
// LAN) decides which route a request gets; Dispatch only carries it.
//
// Every proxied route carries the host it dials (applyProjectRoutes and
// the reserved route builders set it), so a route without one is a
// daemon bug: it is refused rather than dialed somewhere guessed.
func Dispatch(w http.ResponseWriter, r *http.Request, rt Route) {
	host := StripPort(r.Host)
	backendHost := rt.BackendHost
	if backendHost == "" {
		daemonlog.Errorf(r.Context(), "proxy: route %s of project %s has no backend host; refusing to dial it", rt.Hostname, rt.Project)
		write500NoBackendHost(w, host)
		return
	}
	target, _ := url.Parse(fmt.Sprintf("http://%s:%d", backendHost, rt.BackendPort))
	rev := httputil.NewSingleHostReverseProxy(target)
	rev.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// Backend dial/copy failed. Log with the error string so a
		// silent "site can't be reached" leaves a breadcrumb naming
		// the backend it couldn't reach.
		daemonlog.Infof(r.Context(), "route: proxy: 502 backend-down host=%s backend=%s:%d: %v", host, backendHost, rt.BackendPort, err)
		write502BackendDown(w, host, backendHost, rt.BackendPort, err)
	}
	rev.ServeHTTP(w, r)
}

// WriteNoRoute answers 502: no route is configured for host.
func WriteNoRoute(w http.ResponseWriter, host string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	fmt.Fprintf(w, "devm: no route configured for %s\n\n", host)
	// `files.<project>.<tld>` is reserved for the bundled filestash
	// service — the daemon registers it when the project starts, so a
	// bare "no route" for a files.* host almost always means
	// the project is stopped (or was just torn down). Steer users
	// there rather than at a devm.yaml edit that would collide with
	// the reserved route.
	if strings.HasPrefix(host, "files.") {
		fmt.Fprintf(w, "`files.<project>.<tld>` is reserved for the bundled filestash\n")
		fmt.Fprintf(w, "service — devm registers it when the project starts.\n")
		fmt.Fprintf(w, "If you see this error, the project is likely stopped:\n")
		fmt.Fprintf(w, "  - run `devm start` in the project directory\n")
		return
	}
	fmt.Fprintf(w, "to add one:\n")
	fmt.Fprintf(w, "  - declare service.hostname: %s in devm.yaml\n", host)
	fmt.Fprintf(w, "  - run `devm reconcile`\n")
}

func write500NoBackendHost(w http.ResponseWriter, host string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprintf(w, "devm: the route for %s has no backend to dial; this is a devm bug, see the daemon's error log\n", host)
}

func write502BackendDown(w http.ResponseWriter, host, backendHost string, port int, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	fmt.Fprintf(w, "devm: no service listening at %s → %s:%s\n\n",
		host, backendHost, strconv.Itoa(port))
	fmt.Fprintf(w, "is your dev server running?\n")
	fmt.Fprintf(w, "  `devm start` brings the sandbox up\n\n")
	fmt.Fprintf(w, "(%v)\n", err)
}
