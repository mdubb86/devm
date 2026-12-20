package host

import (
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
	"github.com/mdubb86/devm/internal/secret"
)

// Any byte sequence a secret holds comes back unchanged: newlines,
// unicode, invalid UTF-8 and the empty value all survive.
func TestSecretRoundTrip_Bytes(t *testing.T) {
	hc := freshHost(t)
	random := make([]byte, 4096)
	_, err := rand.Read(random)
	require.NoError(t, err)
	for name, value := range map[string][]byte{
		"empty":   {},
		"newline": []byte("a\nb"),
		"unicode": []byte("ü✓"),
		"random":  random,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			_, err := hc.SecretSet(ctx, &hostv1.SecretSetRequest{Project: "proj", Name: name, Value: value})
			require.NoError(t, err)
			got, err := hc.SecretGet(ctx, &hostv1.SecretGetRequest{Project: "proj", Name: name})
			require.NoError(t, err)
			assert.Equal(t, len(value), len(got.GetValue()))
			assert.True(t, string(value) == string(got.GetValue()), "value changed on the way through")
		})
	}
}

// A secret that is not there is the store's own "secret not found",
// for get and delete alike.
func TestSecretGet_NotFoundMessageUnchanged(t *testing.T) {
	hc := freshHost(t)
	ctx := t.Context()
	_, err := hc.SecretGet(ctx, &hostv1.SecretGetRequest{Project: "proj", Name: "missing"})
	requireStatus(t, err, codes.NotFound, secret.ErrNotFound.Error())

	_, err = hc.SecretDelete(ctx, &hostv1.SecretDeleteRequest{Project: "proj", Name: "missing"})
	requireStatus(t, err, codes.NotFound, secret.ErrNotFound.Error())
}

// secretNames is the names of project's secrets.
func secretNames(t *testing.T, hc hostv1.HostServiceClient, project string) []string {
	t.Helper()
	resp, err := hc.SecretList(t.Context(), &hostv1.SecretListRequest{Project: project})
	require.NoError(t, err)
	return resp.GetNames()
}

// setSecret stores value as project's secret name.
func setSecret(t *testing.T, hc hostv1.HostServiceClient, project, name, value string) {
	t.Helper()
	_, err := hc.SecretSet(t.Context(), &hostv1.SecretSetRequest{Project: project, Name: name, Value: []byte(value)})
	require.NoError(t, err)
}

func TestSecretList_OnlyTheProject(t *testing.T) {
	hc := freshHost(t)
	setSecret(t, hc, "alpha", "x", "1")
	setSecret(t, hc, "alpha", "y", "2")
	setSecret(t, hc, "beta", "z", "3")

	assert.ElementsMatch(t, []string{"x", "y"}, secretNames(t, hc, "alpha"))
	assert.Empty(t, secretNames(t, hc, "empty"))
}

func TestSecretDelete_Removes(t *testing.T) {
	hc := freshHost(t)
	ctx := t.Context()
	setSecret(t, hc, "proj", "x", "1")
	_, err := hc.SecretDelete(ctx, &hostv1.SecretDeleteRequest{Project: "proj", Name: "x"})
	require.NoError(t, err)

	_, err = hc.SecretGet(ctx, &hostv1.SecretGetRequest{Project: "proj", Name: "x"})
	assert.Equal(t, codes.NotFound, status.Code(err), "%v", err)
	assert.Empty(t, secretNames(t, hc, "proj"))
}

// A project or secret name the store will not use is a bad request,
// never a write outside the store.
func TestSecret_RejectsABadRequest(t *testing.T) {
	hc := freshHost(t)
	ctx := t.Context()
	set := func(project, name string) error {
		_, err := hc.SecretSet(ctx, &hostv1.SecretSetRequest{Project: project, Name: name, Value: []byte("v")})
		return err
	}
	for name, call := range map[string]func() error{
		"set bad project": func() error { return set("../p", "x") },
		"set bad name":    func() error { return set("p", "../x") },
		"set no name":     func() error { return set("p", "") },
		"set scratch":     func() error { return set("p", ".tmp-x") },
		"get bad name": func() error {
			_, err := hc.SecretGet(ctx, &hostv1.SecretGetRequest{Project: "p", Name: ".."})
			return err
		},
		"list bad": func() error {
			_, err := hc.SecretList(ctx, &hostv1.SecretListRequest{Project: "../p"})
			return err
		},
		"delete bad name": func() error {
			_, err := hc.SecretDelete(ctx, &hostv1.SecretDeleteRequest{Project: "p", Name: "a/b"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, codes.InvalidArgument, status.Code(call()))
		})
	}
}
