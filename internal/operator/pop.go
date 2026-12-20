package operator

import (
	"context"
	"fmt"
	"os/exec"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// popExecOpen is the test-injection seam for the `open` invocation.
// Production uses exec.CommandContext; tests override to record argv
// without launching anything.
var popExecOpen = func(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "open", args...).Run()
}

// openPops opens on the Mac each URL a pop request on view's stream
// names, and answers the host, until life ends. Each runs on its own
// goroutine: the watch loop never waits on an open.
func openPops(life context.Context, host hostv1.HostServiceClient, view *operatorView) {
	view.onPop(func(req *hostv1.PopRequest) { go openPop(life, host, req) })
}

// openPop runs `open` on req's URL and answers the host with how it
// went. The host logs the outcome, failed or not, since only the host
// knows the project. When the host cannot take the answer, the record
// saying so carries a failed open, which would otherwise go unlogged.
func openPop(ctx context.Context, host hostv1.HostServiceClient, req *hostv1.PopRequest) {
	res := &hostv1.PopResultRequest{Id: req.GetId()}
	if err := popExecOpen(ctx, req.GetUrl()); err != nil {
		res.Error = proto.String(err.Error())
	}
	_, err := host.PopResult(ctx, res)
	if err == nil {
		return
	}
	openFailed := ""
	if res.Error != nil {
		openFailed = fmt.Sprintf("; its open of %s failed: %s", req.GetUrl(), res.GetError())
	}
	switch {
	case status.Code(err) == codes.NotFound:
		daemonlog.Infof(ctx, "pop: the host no longer waits on pop %d; this answer came late%s", req.GetId(), openFailed)
	case ctx.Err() != nil:
		daemonlog.Infof(ctx, "pop: the daemon stopped before pop %d was answered%s", req.GetId(), openFailed)
	default:
		daemonlog.Errorf(ctx, "pop: answer pop %d: %v%s", req.GetId(), err, openFailed)
	}
}
