package operator

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
)

// operatorLocalZone is the operator tests' local zone.
var operatorLocalZone = time.FixedZone("UTC-8", -8*60*60)

// TestMain readies the process for the operator tests, before any test
// runs.
func TestMain(m *testing.M) {
	// A test that allocates a project IP stubs the pool-IP check itself;
	// one that forgot fails here instead of asking a root helper.
	probeIPInUse = func(_ identity.Config, ip string) (bool, error) {
		return false, fmt.Errorf("unit test reached probeIPInUse for %s without stubbing it", ip)
	}
	// A fixed local zone that is not UTC, so a golden carrying a
	// local-time offset is the same on every machine. It is set before
	// any goroutine runs: swapping time.Local inside a test races with
	// every goroutine calling time.Now.
	time.Local = operatorLocalZone
	os.Exit(m.Run())
}

// An operator test that allocates without stubbing the pool-IP check
// fails: the check answers an error naming the address, and the
// allocation fails with it, never reading the address as free.
func TestOperatorTests_ProbeIsStubbedFailLoud(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	book, err := loadAddressBook(identity.Prod)
	require.NoError(t, err)

	_, err = book.allocate("p")

	require.ErrorContains(t, err, "unit test reached probeIPInUse for 127.42.0.1 without stubbing it")
	require.Empty(t, book.all())
}
