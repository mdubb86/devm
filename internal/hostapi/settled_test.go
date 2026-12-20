package hostapi

import (
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSettledRevision_RoundTrip(t *testing.T) {
	if rev := SettledRevisionOf(WithSettledRevision(status.New(codes.FailedPrecondition, "x"), 7).Err()); rev == nil || *rev != 7 {
		t.Errorf("SettledRevisionOf(with 7) = %v; want 7", rev)
	}

	for name, err := range map[string]error{
		"a status without the detail": status.Error(codes.Internal, "y"),
		"a non-status error":          errors.New("z"),
	} {
		if rev := SettledRevisionOf(err); rev != nil {
			t.Errorf("SettledRevisionOf(%s) = %d; want nil", name, *rev)
		}
	}
}
