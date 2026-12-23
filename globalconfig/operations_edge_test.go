package globalconfig_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/vercel/vercel-go/globalconfig"
)

func operationClient(t *testing.T, handler http.HandlerFunc) *globalconfig.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token=synthetic-token&version=2", &globalconfig.ClientOptions{DisableDevelopmentCache: true})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestConsistentOperations(t *testing.T) {
	client := operationClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Edge-Config-Min-Updated-At"); got != "9007199254740991" {
			t.Errorf("%s %s consistency header = %q", r.Method, r.URL.Path, got)
		}
		switch r.URL.Path {
		case "/ecfg_example/item/key":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte(`9007199254740993`))
		case "/ecfg_example/items":
			_, _ = w.Write([]byte(`{"key":{"nested":[9007199254740993]},"empty":null}`))
		case "/ecfg_example/digest":
			w.Header().Set("X-Edge-Config-Digest", "header")
			_, _ = w.Write([]byte(`"body"`))
		default:
			t.Error("unexpected path")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	opts := &globalconfig.ReadOptions{ConsistentRead: true}
	got, err := client.Get(t.Context(), "key", opts)
	if err != nil || string(got.Data) != `9007199254740993` {
		t.Errorf("Get = %s, %v", got.Data, err)
	}
	has, err := client.Has(t.Context(), "key", opts)
	if err != nil || !has.Exists {
		t.Errorf("Has = %v, %v", has, err)
	}
	all, err := client.GetAll(t.Context(), []string{"key", "empty", "missing"}, opts)
	if err != nil || len(all.Items) != 2 || string(all.Items["key"]) != `{"nested":[9007199254740993]}` || string(all.Items["empty"]) != "null" {
		t.Errorf("GetAll = %v, %v", all, err)
	}
	digest, err := client.Digest(t.Context(), opts)
	if err != nil || digest.Digest != "body" {
		t.Errorf("Digest = %v, %v", digest, err)
	}
}

func TestBlankOperations(t *testing.T) {
	client := operationClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP request") })
	has, err := client.Has(t.Context(), " \t\n", nil)
	if err != nil || has.Exists {
		t.Errorf("Has = %v, %v", has, err)
	}
	for _, keys := range [][]string{{}, {"", " \t", "\n"}} {
		all, err := client.GetAll(t.Context(), keys, nil)
		if err != nil || all.Items == nil || len(all.Items) != 0 {
			t.Errorf("GetAll(%q) = %v, %v", keys, all, err)
		}
	}
}

func TestOperationStatusErrors(t *testing.T) {
	for _, status := range []int{401, 404, 500, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			client := operationClient(t, func(w http.ResponseWriter, r *http.Request) {
				if status != 404 || !strings.Contains(r.URL.Path, "/item/") {
					w.Header().Set("X-Edge-Config-Digest", "present")
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte("private-response"))
			})
			_, get := client.Get(t.Context(), "key", nil)
			_, has := client.Has(t.Context(), "key", nil)
			_, all := client.GetAll(t.Context(), nil, nil)
			_, digest := client.Digest(t.Context(), nil)
			for name, err := range map[string]error{"Get": get, "Has": has, "GetAll": all, "Digest": digest} {
				var api *globalconfig.APIError
				if !errors.As(err, &api) || api.StatusCode != status || errors.Is(err, globalconfig.ErrNotFound) {
					t.Errorf("%s: want APIError %d, got %T", name, status, err)
				}
				if err != nil && strings.Contains(err.Error(), "private-response") {
					t.Errorf("%s leaked response", name)
				}
			}
		})
	}
}

func TestInvalidOperationResponses(t *testing.T) {
	for _, body := range []string{`{"private-response":`, `null`, `[]`, `42`, `true`} {
		t.Run(body, func(t *testing.T) {
			client := operationClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
			_, all := client.GetAll(t.Context(), nil, nil)
			_, digest := client.Digest(t.Context(), nil)
			errs := map[string]error{"GetAll": all, "Digest": digest}
			if strings.Contains(body, "private-response") {
				_, errs["Get"] = client.Get(t.Context(), "key", nil)
			}
			for name, err := range errs {
				if err == nil || errors.Is(err, globalconfig.ErrNotFound) || strings.Contains(err.Error(), "private-response") {
					t.Errorf("%s: expected redacted decode error, got %T", name, err)
				}
			}
		})
	}
}

func FuzzKeyRoundTrip(f *testing.F) {
	for _, key := range []string{".", "..", "a/b?x=1&key=z#frag", " %2F+\u96ea ", "\x00\n"} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if strings.TrimSpace(key) == "" || len(key) > 4096 {
			t.Skip()
		}
		client := operationClient(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if !slices.Equal(q["version"], []string{"2"}) {
				t.Error("wrong version")
			}
			if r.URL.Path == "/ecfg_example/items" {
				if len(q) != 2 || !slices.Equal(q["key"], []string{key, "middle", key}) {
					t.Error("subset did not round trip")
				}
			} else {
				segment, ok := strings.CutPrefix(r.URL.EscapedPath(), "/ecfg_example/item/")
				decoded, err := url.PathUnescape(segment)
				if !ok || strings.Contains(segment, "/") || segment == "." || segment == ".." || err != nil || decoded != key || len(q) != 1 {
					t.Error("item key did not round trip")
				}
			}
			_, _ = w.Write([]byte(`{}`))
		})
		{
			_, err := client.Get(t.Context(), key, nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		{
			_, err := client.Has(t.Context(), key, nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		{
			_, err := client.GetAll(t.Context(), []string{key, " ", "middle", key}, nil)
			if err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestCanceledReadRedaction(t *testing.T) {
	client := operationClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP request") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := client.Get(ctx, "key", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %T", err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "synthetic-token") {
		t.Fatal("credential exposed in formatted cancellation error")
	}
}

func FuzzConnectionRedaction(f *testing.F) {
	for _, suffix := range []string{"ok", "%ZZ", "%0D%0A", "&token=duplicate", "#fragment"} {
		f.Add(suffix)
	}
	f.Fuzz(func(t *testing.T, suffix string) {
		const marker = "synthetic-private-marker"
		client, err := globalconfig.NewFromConnectionString("https://example.test/ecfg_example?token="+marker+suffix, nil)
		for _, value := range []any{client, err} {
			if strings.Contains(fmt.Sprintf("%v %+v %#v", value, value, value), marker) {
				t.Fatal("credential exposed in formatted output")
			}
		}
	})
}
