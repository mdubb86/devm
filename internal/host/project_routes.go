package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/schema"
)

// RoutesForConfig returns the routes of c's services — every service
// that declares both a hostname and a port. A proxied (non-direct)
// service's BackendHost is left unset: it is the project's allocated IP,
// substituted when the routes are applied (applyProjectRoutes). Direct
// services are DNS-only and have no backend.
func RoutesForConfig(c schema.Config) []route.Route {
	var out []route.Route
	for _, svc := range c.Services.Entries {
		if svc.Hostname == "" || svc.Port == 0 {
			continue
		}
		out = append(out, route.Route{
			Hostname:    svc.Hostname,
			BackendPort: svc.Port,
			Project:     c.Project.Name,
			ExposeHost:  svc.ExposeHost,
			Direct:      svc.Direct,
		})
	}
	return out
}

// NoProjectIPError means proxied routes were applied for a project with
// no IP: its VM is not started.
type NoProjectIPError struct {
	Project string
}

func (e *NoProjectIPError) Error() string {
	return fmt.Sprintf("no projectIP allocated for %q — start the VM first: `devm start`", e.Project)
}

// applyProjectRoutes is the one write path for a project's user routes:
// it substitutes the project's IP as BackendHost for proxied routes,
// replaces the project's route set and starts or stops the LAN listener
// to match. proxy is nil when no LAN listener runs yet (a daemon
// restart's recovery) and in tests that do not exercise it.
func applyProjectRoutes(ctx context.Context, routes *route.Routes, proxy *ProxyServer, project string, items []route.Route) error {
	resolved := make([]route.Route, 0, len(items))
	for _, rt := range items {
		if !rt.Direct {
			info, ok := ironProxyState.get(project)
			if !ok || info.ProjectIP == "" {
				return &NoProjectIPError{Project: project}
			}
			rt.BackendHost = info.ProjectIP
		}
		resolved = append(resolved, rt)
	}
	if err := routes.Apply(project, resolved); err != nil {
		return err
	}
	if proxy != nil {
		return reconcileLANFor(ctx, proxy, routes, project, resolved)
	}
	return nil
}

// reconcileLANFor starts or stops the shared LAN listener after
// project's routes changed to own. The listener serves every project's
// exposed routes, so a failure fails the change only when own has an
// exposed route; otherwise it is another project's problem, logged as
// a daemon error, and the change goes on.
func reconcileLANFor(ctx context.Context, proxy *ProxyServer, routes *route.Routes, project string, own []route.Route) error {
	err := reconcileLAN(ctx, proxy, routes, lanDispatchPort)
	if err == nil {
		return nil
	}
	for _, r := range own {
		if r.ExposeHost {
			return fmt.Errorf("the routes of %s are installed, but the LAN listener: %w", project, err)
		}
	}
	daemonlog.Errorf(ctx, "routes: the LAN listener other projects' exposed routes need, after a change to %s: %v (continuing)", project, err)
	return nil
}

// installConfigRoutes installs the routes of c, the config a start,
// adopt or reconcile applies. Leftover routes from before a stop are
// replaced, so hostnames approved meanwhile are installed.
//
// A hostname the table refuses (*route.HostnameCollisionError) is the user's
// to fix: it comes back as warning, and the project's routes stand as
// they were. Any other failure is the daemon's and is returned.
func installConfigRoutes(ctx context.Context, routes *route.Routes, proxy *ProxyServer, project string, c schema.Config) (warning string, err error) {
	err = applyProjectRoutes(ctx, routes, proxy, project, RoutesForConfig(c))
	var collision *route.HostnameCollisionError
	if errors.As(err, &collision) {
		return fmt.Sprintf("routes: %v", err), nil
	}
	return "", err
}

// dropUserRoutesFn is dropUserRoutes, held in a var so a test can
// observe when a stop calls it.
var dropUserRoutesFn = dropUserRoutes

// dropUserRoutes removes all of project's user routes; its reserved
// routes stay. It runs before the IP the proxied ones dial is unbound
// (unbindProjectIPAndRoutes).
func dropUserRoutes(ctx context.Context, routes *route.Routes, proxy *ProxyServer, project string) error {
	return applyProjectRoutes(ctx, routes, proxy, project, nil)
}
