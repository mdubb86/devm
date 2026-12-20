package porttest

import (
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestFree_NothingListens(t *testing.T) {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(Free(t)))
	_, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial %s: want connection refused, got %v", addr, err)
	}
}
