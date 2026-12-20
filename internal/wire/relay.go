package wire

import (
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// MaxEventLine bounds one line of a relayed host stream. A guest output
// line is up to 1 MiB, and JSON escaping can grow a byte to six
// (\u00XX).
const MaxEventLine = 8 << 20

// RelayEvent is an event of a relayed host stream; one kind of it is
// the relay's own failure (hostv1.RelayFailure).
type RelayEvent interface {
	proto.Message
	GetFailure() *hostv1.RelayFailure
}
