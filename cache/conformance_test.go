package cache

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"testing"
)

func TestReservedItemKeys(t *testing.T) {
	reserved := []string{"revalidate", "invalidate", "areTagsTouched", "mostRecentTagExpiration", "x-size", "x-tags:", "x-tags:metadata"}
	client := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("reserved key reached HTTP server") }, &ClientOptions{KeyHashFunction: func(key string) string { return key }})
	for _, key := range reserved {
		t.Run(key, func(t *testing.T) {
			_, getErr := client.Get(t.Context(), key, nil)
			for operation, err := range map[string]error{
				"get":    getErr,
				"set":    client.Set(t.Context(), key, 42, nil),
				"delete": client.Delete(t.Context(), key, nil),
			} {
				var validation *ValidationError
				if !errors.As(err, &validation) || validation.Parameter != "key" {
					t.Errorf("%s: expected key validation error, got %v", operation, err)
				}
			}
		})
	}
}

func TestReservedKeysAfterTransformation(t *testing.T) {
	client := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, nil)
	for _, key := range []string{"revalidate", "invalidate", "areTagsTouched", "mostRecentTagExpiration", "x-size", "x-tags:", "x-tags:metadata"} {
		// The original name is harmless with the default hash.
		_, err := client.itemURL(key)
		if err != nil {
			t.Errorf("default hash of %q: %v", key, err)
		}
		// It is also harmless when a namespace prefixes an identity hash.
		namespaced, err := NewFromEnv(&ClientOptions{Namespace: "app", KeyHashFunction: func(key string) string { return key }})
		if err != nil {
			t.Fatal(err)
		}
		target, err := namespaced.itemURL(key)
		if err != nil || target != client.endpoint+url.PathEscape("app$"+key) {
			t.Errorf("namespaced %q: %q, %v", key, target, err)
		}
	}
	for _, opts := range []ClientOptions{
		{Namespace: "in", NamespaceSeparator: "vali", KeyHashFunction: func(string) string { return "date" }},
		{Namespace: "x", NamespaceSeparator: "-", KeyHashFunction: func(string) string { return "size" }},
		{Namespace: "x-tags", NamespaceSeparator: ":", KeyHashFunction: func(string) string { return "metadata" }},
	} {
		transformed, err := NewFromEnv(&opts)
		if err != nil {
			t.Fatal(err)
		}
		_, getErr := transformed.Get(t.Context(), "ordinary", nil)
		for operation, err := range map[string]error{
			"get":    getErr,
			"set":    transformed.Set(t.Context(), "ordinary", 42, nil),
			"delete": transformed.Delete(t.Context(), "ordinary", nil),
		} {
			var validation *ValidationError
			if !errors.As(err, &validation) {
				t.Errorf("%s accepted reserved transformed key: %v", operation, err)
			}
		}
	}
}

func TestWireKeyConformance(t *testing.T) {
	// Language-neutral vectors generated with JS charCodeAt (UTF-16 units).
	// In particular, supplementary Unicode must not be hashed as code points.
	data, err := os.ReadFile("testdata/wire-keys.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Key       string `json:"key"`
		Namespace string `json:"namespace"`
		Separator string `json:"separator"`
		Wire      string `json:"wire"`
	}
	err = json.Unmarshal(data, &vectors)
	if err != nil {
		t.Fatal(err)
	}
	base := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP request") }, nil)
	for _, vector := range vectors {
		client, err := NewFromEnv(&ClientOptions{Namespace: vector.Namespace, NamespaceSeparator: vector.Separator})
		if err != nil {
			t.Fatal(err)
		}
		target, err := client.itemURL(vector.Key)
		if err != nil || target != base.endpoint+url.PathEscape(vector.Wire) {
			t.Errorf("%+v: %q, %v", vector, target, err)
		}
	}
}

func TestSetDefaultName(t *testing.T) {
	client := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		if _, present := r.Header["X-Vercel-Cache-Item-Name"]; present {
			t.Error("empty Name should omit display name")
		}
	}, nil)
	for _, options := range []*SetOptions{nil, {}} {
		err := client.Set(t.Context(), "original key", 42, options)
		if err != nil {
			t.Fatal(err)
		}
	}
}
