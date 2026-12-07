package cache

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReservedItemKeys(t *testing.T) {
	reserved := []string{"revalidate", "invalidate", "areTagsTouched", "mostRecentTagExpiration", "x-size", "x-tags:", "x-tags:metadata"}
	client := testClient(t, func(http.ResponseWriter, *http.Request) { assert.Fail(t, "reserved key reached HTTP server") }, &ClientOptions{KeyHashFunction: func(key string) string { return key }})
	for _, key := range reserved {
		t.Run(key, func(t *testing.T) {
			_, getErr := client.Get(t.Context(), key, nil)
			for operation, err := range map[string]error{
				"get":    getErr,
				"set":    client.Set(t.Context(), key, 42, nil),
				"delete": client.Delete(t.Context(), key, nil),
			} {
				var validation *ValidationError
				require.ErrorAs(t, err, &validation, operation)
				require.Equal(t, "key", validation.Parameter, operation)
			}
		})
	}
}

func TestReservedKeysAfterTransformation(t *testing.T) {
	client := testClient(t, func(http.ResponseWriter, *http.Request) { assert.Fail(t, "unexpected request") }, nil)
	for _, key := range []string{"revalidate", "invalidate", "areTagsTouched", "mostRecentTagExpiration", "x-size", "x-tags:", "x-tags:metadata"} {
		// The original name is harmless with the default hash.
		_, err := client.itemURL(key)
		require.NoError(t, err, "default hash of %q", key)
		// It is also harmless when a namespace prefixes an identity hash.
		namespaced, err := NewFromEnv(&ClientOptions{Namespace: "app", KeyHashFunction: func(key string) string { return key }})
		require.NoError(t, err)
		target, err := namespaced.itemURL(key)
		require.NoError(t, err, "namespaced %q", key)
		require.Equal(t, client.endpoint+url.PathEscape("app$"+key), target)
	}
	for _, opts := range []ClientOptions{
		{Namespace: "in", NamespaceSeparator: "vali", KeyHashFunction: func(string) string { return "date" }},
		{Namespace: "x", NamespaceSeparator: "-", KeyHashFunction: func(string) string { return "size" }},
		{Namespace: "x-tags", NamespaceSeparator: ":", KeyHashFunction: func(string) string { return "metadata" }},
	} {
		transformed, err := NewFromEnv(&opts)
		require.NoError(t, err)
		_, getErr := transformed.Get(t.Context(), "ordinary", nil)
		for operation, err := range map[string]error{
			"get":    getErr,
			"set":    transformed.Set(t.Context(), "ordinary", 42, nil),
			"delete": transformed.Delete(t.Context(), "ordinary", nil),
		} {
			var validation *ValidationError
			require.ErrorAs(t, err, &validation, "%s accepted reserved transformed key", operation)
		}
	}
}

func TestWireKeyConformance(t *testing.T) {
	// Language-neutral vectors: hex SHA-256 over UTF-8, generated with Python
	// hashlib and checked against the @vercel/functions digests listed in
	// vercel/vercel-py#569.
	data, err := os.ReadFile("testdata/wire-keys.json")
	require.NoError(t, err)
	var vectors []struct {
		Key       string `json:"key"`
		Namespace string `json:"namespace"`
		Separator string `json:"separator"`
		Wire      string `json:"wire"`
	}
	require.NoError(t, json.Unmarshal(data, &vectors))
	require.NotEmpty(t, vectors)
	base := testClient(t, func(http.ResponseWriter, *http.Request) { assert.Fail(t, "unexpected HTTP request") }, nil)
	for _, vector := range vectors {
		client, err := NewFromEnv(&ClientOptions{Namespace: vector.Namespace, NamespaceSeparator: vector.Separator})
		require.NoError(t, err)
		target, err := client.itemURL(vector.Key)
		require.NoError(t, err, "%+v", vector)
		require.Equal(t, base.endpoint+url.PathEscape(vector.Wire), target, "%+v", vector)
	}
}

func TestSetDefaultName(t *testing.T) {
	client := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		assert.NotContains(t, r.Header, "X-Vercel-Cache-Item-Name", "empty Name should omit display name")
	}, nil)
	for _, options := range []*SetOptions{nil, {}} {
		require.NoError(t, client.Set(t.Context(), "original key", 42, options))
	}
}
