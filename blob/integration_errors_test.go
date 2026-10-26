//go:build token_test

package blob

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIntegrationInvalidCredentialsAreRejected(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			ctx := testContext(t)

			// The store is real but the secret is not
			client, err := NewFromToken(mutateTokenSecret(store.token), &ClientOptions{
				Access:     store.access,
				HTTPClient: newIntegrationHTTPClient(),
			})
			require.NoError(t, err)

			_, err = client.List(ctx, nil)
			blobError := requireBlobError(t, err)
			require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, blobError.StatusCode)
			require.ErrorIs(t, err, ErrAccess)

			var accessErr *AccessDeniedError
			require.ErrorAs(t, err, &accessErr)

			// Writes are rejected for both store classes because they always require a credential
			_, err = client.Put(ctx, testPathname(t, "denied.txt"), []byte("denied"), nil)
			require.ErrorIs(t, err, ErrAccess)
		})
	}
}

func TestIntegrationUnknownStoreIsRejected(t *testing.T) {
	store := requireStore(t, "public")
	ctx := testContext(t)

	// Replace the store segment of the token so it addresses a store that does not exist
	segments := strings.SplitN(store.token, "_", 5)
	require.Len(t, segments, 5, "a read-write token has a store segment")
	segments[3] = "z" + strings.Repeat("0", max(len(segments[3])-1, 1))

	client, err := NewFromToken(strings.Join(segments, "_"), &ClientOptions{
		Access:     store.access,
		HTTPClient: newIntegrationHTTPClient(),
	})
	require.NoError(t, err)

	_, err = client.List(ctx, nil)
	blobError := requireBlobError(t, err)
	require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, blobError.StatusCode)
	require.NotEmpty(t, blobError.Code)
	require.NotEmpty(t, blobError.Error())
}

func TestIntegrationCanceledContextAbortsRequests(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			// Cancellation must be reported as one category regardless of the operation
			_, err := client.List(ctx, nil)
			require.ErrorIs(t, err, ErrRequestAborted)
			require.ErrorIs(t, err, context.Canceled)

			_, err = client.Put(ctx, testPathname(t, "aborted.txt"), []byte("aborted"), nil)
			require.ErrorIs(t, err, ErrRequestAborted)

			_, err = client.Get(ctx, testPathname(t, "aborted.txt"), nil)
			require.ErrorIs(t, err, ErrRequestAborted)

			_, err = client.Head(ctx, testPathname(t, "aborted.txt"), nil)
			require.ErrorIs(t, err, ErrRequestAborted)
		})
	}
}

func TestIntegrationEnvironmentTokenAuthenticatesRequests(t *testing.T) {
	store := requireStore(t, "public")
	withoutEnvironmentOIDCCredential(t)
	t.Setenv(tokenEnvironment, store.token)

	client, err := NewFromEnv(&ClientOptions{HTTPClient: newIntegrationHTTPClient()})
	require.NoError(t, err)

	// The environment token is resolved at construction, so it names the store the same way a configured one does
	require.NotEmpty(t, client.StoreID(), "the environment token embeds the store it addresses")

	ctx := testContext(t)
	data := []byte("authenticated by the environment")
	created := putTestObject(t, ctx, client, "environment.txt", data)
	requireObjectContent(t, ctx, client, store, created.URL, data)
}

func TestIntegrationTokenSourceResolvesEveryRequest(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			reference := newStoreClient(t, store)
			ctx := testContext(t)
			calls := 0

			// This is the shape an application uses with a rotating Vercel OIDC credential
			client, err := NewFromTokenSource(
				func(_ context.Context) (string, error) {
					calls++
					return store.token, nil
				},
				&NewFromTokenSourceOptions{
					ClientOptions: ClientOptions{
						Access:     store.access,
						HTTPClient: newIntegrationHTTPClient(),
					},
					StoreID: reference.StoreID(),
				},
			)
			require.NoError(t, err)
			require.Equal(t, reference.StoreID(), client.StoreID())

			data := []byte("resolved per request")
			created := putTestObject(t, ctx, client, "token-source.txt", data)
			// A host is case insensitive, so the store id appears lowercased in the URL
			host := strings.ToLower("https://" + client.StoreID() + "." + string(store.access) + ".blob.vercel-storage.com/")
			require.True(t, strings.HasPrefix(strings.ToLower(created.URL), host), "URL %q addresses the configured store", created.URL)

			requireObjectContent(t, ctx, client, store, created.URL, data)
			require.GreaterOrEqual(t, calls, 2, "the token source is invoked for every request")
		})
	}
}
