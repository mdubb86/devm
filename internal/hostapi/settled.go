package hostapi

import (
	"fmt"

	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// WithSettledRevision is st with rev attached as a SettledRevision
// detail: the host's revision once a failed start's or reconcile's
// writes are all published.
func WithSettledRevision(st *status.Status, rev uint64) *status.Status {
	withRev, err := st.WithDetails(&hostv1.SettledRevision{Revision: rev})
	if err != nil {
		// Only an OK status or a detail that cannot be marshalled is
		// refused, and neither reaches here.
		panic(fmt.Sprintf("attach the settled revision to %v: %v", st.Err(), err))
	}
	return withRev
}

// SettledRevisionOf is the SettledRevision detail of err's status, or
// nil when it carries none: the operator stopped reading before the
// host answered.
func SettledRevisionOf(err error) *uint64 {
	for _, d := range status.Convert(err).Details() {
		if s, ok := d.(*hostv1.SettledRevision); ok {
			rev := s.GetRevision()
			return &rev
		}
	}
	return nil
}
