package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// SecretSet stores value as project's secret name.
func (c *Client) SecretSet(ctx context.Context, project, name string, value []byte) error {
	return c.postProto(ctx, "/project/secret/set", &hostv1.SecretSetRequest{Project: project, Name: name, Value: value}, &hostv1.SecretSetResponse{})
}

// SecretGet is project's secret name. A missing secret is a
// *HostNotFound.
func (c *Client) SecretGet(ctx context.Context, project, name string) ([]byte, error) {
	resp := &hostv1.SecretGetResponse{}
	if err := c.postProto(ctx, "/project/secret/get", &hostv1.SecretGetRequest{Project: project, Name: name}, resp); err != nil {
		return nil, err
	}
	return resp.GetValue(), nil
}

// SecretList is the names of project's secrets.
func (c *Client) SecretList(ctx context.Context, project string) ([]string, error) {
	resp := &hostv1.SecretListResponse{}
	if err := c.postProto(ctx, "/project/secret/list", &hostv1.SecretListRequest{Project: project}, resp); err != nil {
		return nil, err
	}
	return resp.GetNames(), nil
}

// SecretDelete removes project's secret name. A missing secret is a
// *HostNotFound.
func (c *Client) SecretDelete(ctx context.Context, project, name string) error {
	return c.postProto(ctx, "/project/secret/delete", &hostv1.SecretDeleteRequest{Project: project, Name: name}, &hostv1.SecretDeleteResponse{})
}
