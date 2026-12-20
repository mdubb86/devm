package operator

import (
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// healCrossWired moves project off oldIP, an address a foreign sshd
// answers, to a fresh one: the book swaps a new address in for oldIP
// (the pool probe skips the squatted address), and the host moves the
// project. The project's browser listeners close before the book lets
// oldIP go, and bind on the new address after the move; after a failed
// swap or move, the address keeper's rule decides them. It returns the
// change the reconcile reports for the move, and the settle revision to
// end the project's operation with: the move's, or reconciled, the
// reconcile's, when no move was asked for.
//
// A failed swap leaves the book holding oldIP, as the host still binds
// it. A move the host answered as failed leaves the host either still
// on oldIP (refused, or failed before its bind) or on no address (a
// failure after the bind is undone), so the book moves back to oldIP:
// the rule then rebinds oldIP, or releases it. A move whose answer never
// came leaves the book holding the new address, since the host may have
// moved there. Nothing hands the squatted address out meanwhile, since
// the pool probe skips it, and the next reconcile finds the cross-wire
// again and heals it.
func (s *Server) healCrossWired(ctx context.Context, project, oldIP string, reconciled *uint64) (*hostv1.ReconcileChange, *uint64, error) {
	s.proxy.close(project)
	newIP, err := s.addresses.book.move(project, oldIP)
	if err != nil {
		return nil, reconciled, status.Errorf(codes.Internal, "ssh endpoint of %s is cross-wired at %s: allocate a new address: %v", project, oldIP, err)
	}
	resp, err := s.hostClient.SetProjectAddress(ctx, &hostv1.SetProjectAddressRequest{Project: project, ProjectIp: newIP})
	if err != nil {
		settled := hostapi.SettledRevisionOf(err)
		if settled != nil {
			if berr := s.addresses.book.moveBack(project, oldIP, newIP); berr != nil {
				daemonlog.Errorf(ctx, "reconcile: %s: move the book back to %s after the failed move to %s: %v", project, oldIP, newIP, berr)
			}
		}
		return nil, settled, status.Errorf(codes.Internal, "ssh endpoint of %s is cross-wired at %s: move it to %s: %s", project, oldIP, newIP, status.Convert(err).Message())
	}
	daemonlog.Infof(ctx, "reconcile: %s: cross-wired at %s, moved to %s", project, oldIP, newIP)
	s.proxy.bindNow("reconcile", project, newIP)
	return sshEndpointHealedChange(oldIP, newIP), &resp.SettledRevision, nil
}

// sshEndpointHealedChange is the reconcile report's change for a move
// off oldIP to newIP.
func sshEndpointHealedChange(oldIP, newIP string) *hostv1.ReconcileChange {
	return &hostv1.ReconcileChange{
		Kind:    "ssh_endpoint_healed",
		Old:     &oldIP,
		New:     &newIP,
		Summary: fmt.Sprintf("~ ssh endpoint healed: %s:22 was answered by a foreign host key, project moved to %s", oldIP, newIP),
	}
}
