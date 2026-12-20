// Package hostapi holds the host gRPC contract (package hostv1, generated
// from proto/) and the in-process connection the CLI uses to reach it.
package hostapi

import (
	"context"
	"errors"
	"fmt"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

const bufSize = 1 << 20

// Dial serves srv on an in-memory listener, with opts, and returns a
// client connected to it. closeFn closes the client connection, stops
// the server, and reports any error the server's serve loop ended with.
func Dial(srv hostv1.HostServiceServer, opts ...grpc.ServerOption) (hostv1.HostServiceClient, func() error, error) {
	lis := bufconn.Listen(bufSize)
	server := grpc.NewServer(opts...)
	hostv1.RegisterHostServiceServer(server, srv)

	served := make(chan error, 1)
	go func() {
		err := server.Serve(lis)
		// Serve reports ErrServerStopped when Stop ran before it started,
		// which happens when the caller closes before the goroutine is
		// scheduled; that is a clean shutdown.
		if errors.Is(err, grpc.ErrServerStopped) {
			err = nil
		}
		served <- err
	}()

	conn, err := grpc.NewClient("passthrough:///hostapi",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		server.Stop()
		return nil, nil, errors.Join(fmt.Errorf("hostapi: dial in-process server: %w", err), <-served)
	}

	closeFn := func() error {
		connErr := conn.Close()
		server.Stop()
		var serveErr error
		if err := <-served; err != nil {
			serveErr = fmt.Errorf("hostapi: in-process server: %w", err)
		}
		if connErr != nil {
			connErr = fmt.Errorf("hostapi: close in-process connection: %w", connErr)
		}
		return errors.Join(connErr, serveErr)
	}
	return hostv1.NewHostServiceClient(conn), closeFn, nil
}
