package host

import (
	"context"

	"google.golang.org/grpc"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// projectRequest is a host request that names the project it is about.
type projectRequest interface{ GetProject() string }

// bindRequestProject binds the project req names to ctx, so what is
// logged while serving it carries the project. A request that names
// none leaves ctx as it is.
func bindRequestProject(ctx context.Context, req any) context.Context {
	if r, ok := req.(projectRequest); ok && r.GetProject() != "" {
		return daemonlog.WithProject(ctx, r.GetProject())
	}
	return ctx
}

func bindProjectUnary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	return handler(bindRequestProject(ctx, req), req)
}

func bindProjectStream(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return handler(srv, &projectStream{ServerStream: ss, ctx: ss.Context()})
}

// projectStream is a server stream whose context carries the project
// its request names. The generated handlers of the host's
// server-streaming methods receive the one request before calling the
// method, so the method sees the bound context.
type projectStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *projectStream) Context() context.Context { return s.ctx }

func (s *projectStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	s.ctx = bindRequestProject(s.ServerStream.Context(), m)
	return nil
}

// Dial serves srv in process as hostapi.Dial does, with each request's
// project bound to the context its handler runs on.
func Dial(srv hostv1.HostServiceServer) (hostv1.HostServiceClient, func() error, error) {
	return hostapi.Dial(srv, grpc.ChainUnaryInterceptor(bindProjectUnary), grpc.ChainStreamInterceptor(bindProjectStream))
}
