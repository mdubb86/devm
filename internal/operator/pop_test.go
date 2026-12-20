package operator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/identity"
)

// popExecOpenMu serialises the tests that swap the package-level
// popExecOpen.
var popExecOpenMu sync.Mutex

// stubPopExecOpen records every open invocation for the rest of the
// test, answering each with nil.
func stubPopExecOpen(t *testing.T) func() []string {
	t.Helper()
	return stubPopExecOpenWith(t, nil)
}

// stubPopExecOpenWith records every open invocation for the rest of the
// test, answering each with err. The returned func reads what was
// recorded.
func stubPopExecOpenWith(t *testing.T, err error) func() []string {
	t.Helper()
	popExecOpenMu.Lock()
	orig := popExecOpen
	var mu sync.Mutex
	captured := []string{}
	popExecOpen = func(_ context.Context, args ...string) error {
		mu.Lock()
		defer mu.Unlock()
		captured = append(captured, args...)
		return err
	}
	t.Cleanup(func() {
		popExecOpen = orig
		popExecOpenMu.Unlock()
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), captured...)
	}
}

// popOperator runs, until the test ends, an operator view of a fake
// host that opens the URLs the host's pop requests name. Each answer
// the operator gives the host arrives on the returned channel.
func popOperator(t *testing.T) (*fakeHost, <-chan *hostv1.PopResultRequest) {
	t.Helper()
	host, hc := newFakeHost(t)
	results := make(chan *hostv1.PopResultRequest, 4)
	host.onPopResult(func(_ context.Context, req *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error) {
		results <- req
		return &hostv1.PopResultResponse{}, nil
	})
	host.fullState()
	view := newOperatorView(identity.Prod.TLD)
	openPops(t.Context(), hc, view)
	startTestView(t, hc, view)
	return host, results
}

// sendPop has host ask the operator to open url, as pop id.
func sendPop(host *fakeHost, id uint64, url string) {
	host.send(&hostv1.WatchEvent{Event: &hostv1.WatchEvent_Pop{Pop: &hostv1.PopRequest{Id: id, Url: url}}})
}

// waitPopResult is the operator's next answer to the host.
func waitPopResult(t *testing.T, results <-chan *hostv1.PopResultRequest) *hostv1.PopResultRequest {
	t.Helper()
	select {
	case res := <-results:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the operator never answered the pop request")
		return nil
	}
}

// The operator opens the URL a pop request names and answers the host
// that it opened. It logs nothing of its own: the host, which knows the
// project, logs the open.
func TestPop_OperatorOpensAndAnswersTheHost(t *testing.T) {
	opened := stubPopExecOpen(t)
	logged := captureLog(t)
	daemonErrs := captureDaemonErrors(t)
	host, results := popOperator(t)

	sendPop(host, 3, "https://files.myproj.test/view/home/devm/notes.txt")
	res := waitPopResult(t, results)

	assert.EqualValues(t, 3, res.GetId())
	assert.Nil(t, res.Error, "an open that worked carries no error")
	assert.Equal(t, []string{"https://files.myproj.test/view/home/devm/notes.txt"}, opened())
	assert.NotContains(t, logged.String(), "notes.txt")
	assert.Empty(t, daemonErrs.String())
}

// An open that fails sends its reason to the host, which logs it with
// the project; the operator does not log it.
func TestPop_OpenFailureIsAnsweredToTheHost(t *testing.T) {
	stubPopExecOpenWith(t, errors.New("no application can open it"))
	daemonErrs := captureDaemonErrors(t)
	host, results := popOperator(t)

	sendPop(host, 4, "https://files.myproj.test/view/home/devm/notes.txt")
	res := waitPopResult(t, results)

	assert.EqualValues(t, 4, res.GetId())
	require.NotNil(t, res.Error)
	assert.Equal(t, "no application can open it", res.GetError())
	assert.NotContains(t, daemonErrs.String(), "no application can open it")
}

// An answer the host no longer waits on is a late reply, not a failure.
func TestOpenPop_LateAnswerIsLoggedNotAnError(t *testing.T) {
	opened := stubPopExecOpen(t)
	daemonErrs := captureDaemonErrors(t)
	logged := captureLog(t)
	host, hc := newFakeHost(t)
	host.onPopResult(func(context.Context, *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error) {
		return nil, status.Error(codes.NotFound, "no pop request 7 is waiting")
	})

	openPop(t.Context(), hc, &hostv1.PopRequest{Id: 7, Url: "https://files.myproj.test/view/a"})

	assert.Equal(t, []string{"https://files.myproj.test/view/a"}, opened())
	assert.Empty(t, daemonErrs.String())
	assert.Contains(t, logged.String(), "pop: the host no longer waits on pop 7")
}

// A failed open whose answer the host no longer waits for is still
// logged: the late-answer record carries it.
func TestOpenPop_LateAnswerCarriesAFailedOpen(t *testing.T) {
	stubPopExecOpenWith(t, errors.New("no application can open it"))
	logged := captureLog(t)
	host, hc := newFakeHost(t)
	host.onPopResult(func(context.Context, *hostv1.PopResultRequest) (*hostv1.PopResultResponse, error) {
		return nil, status.Error(codes.NotFound, "no pop request 8 is waiting")
	})

	openPop(t.Context(), hc, &hostv1.PopRequest{Id: 8, Url: "https://files.myproj.test/view/a"})

	assert.Contains(t, logged.String(), "pop: the host no longer waits on pop 8; this answer came late; its open of https://files.myproj.test/view/a failed: no application can open it")
}
