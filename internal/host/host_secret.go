package host

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/projectname"
	"github.com/mdubb86/devm/internal/secret"
)

// SecretSet stores a project's secret, replacing any value it had.
func (s *hostService) SecretSet(ctx context.Context, req *hostv1.SecretSetRequest) (*hostv1.SecretSetResponse, error) {
	account, err := secretAccount(req.GetProject(), req.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.secrets.Set(account, string(req.GetValue())); err != nil {
		return nil, secretStatus(err)
	}
	daemonlog.Infof(ctx, "secret: %s: set %s", req.GetProject(), req.GetName())
	return &hostv1.SecretSetResponse{}, nil
}

// SecretGet answers a project's secret, or NotFound.
func (s *hostService) SecretGet(_ context.Context, req *hostv1.SecretGetRequest) (*hostv1.SecretGetResponse, error) {
	account, err := secretAccount(req.GetProject(), req.GetName())
	if err != nil {
		return nil, err
	}
	value, err := s.secrets.Get(account)
	if err != nil {
		return nil, secretStatus(err)
	}
	return &hostv1.SecretGetResponse{Value: []byte(value)}, nil
}

// SecretList answers the names of a project's secrets.
func (s *hostService) SecretList(_ context.Context, req *hostv1.SecretListRequest) (*hostv1.SecretListResponse, error) {
	if err := projectname.ValidProjectName(req.GetProject()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	names, err := s.secrets.List(req.GetProject())
	if err != nil {
		return nil, secretStatus(err)
	}
	return &hostv1.SecretListResponse{Names: names}, nil
}

// SecretDelete removes a project's secret, or answers NotFound.
func (s *hostService) SecretDelete(ctx context.Context, req *hostv1.SecretDeleteRequest) (*hostv1.SecretDeleteResponse, error) {
	account, err := secretAccount(req.GetProject(), req.GetName())
	if err != nil {
		return nil, err
	}
	if err := s.secrets.Delete(account); err != nil {
		return nil, secretStatus(err)
	}
	daemonlog.Infof(ctx, "secret: %s: deleted %s", req.GetProject(), req.GetName())
	return &hostv1.SecretDeleteResponse{}, nil
}

// secretAccount is the store's account for project's secret name, or
// InvalidArgument when either is one the store will not use.
func secretAccount(project, name string) (string, error) {
	if err := projectname.ValidProjectName(project); err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	account, err := secret.Account(project, name)
	if err != nil {
		return "", secretStatus(err)
	}
	return account, nil
}

// secretStatus is the gRPC status of a secret store failure: a missing
// secret is NotFound with the store's text, a name the store will not
// use InvalidArgument, anything else Internal.
func secretStatus(err error) error {
	var invalid *secret.InvalidAccountError
	switch {
	case errors.Is(err, secret.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.As(err, &invalid):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
