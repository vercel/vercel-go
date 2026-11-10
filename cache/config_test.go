package cache

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fileClient(t *testing.T) (*Client, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("RUNTIME_CACHE_CONFIG_FILE", path)
	t.Setenv("RUNTIME_CACHE_ENDPOINT", "invalid-unused-endpoint")
	t.Setenv("RUNTIME_CACHE_HEADERS", "invalid-unused-headers")
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "")
	t.Setenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "")
	client, err := NewFromEnv(&ClientOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return client, path
}

func publishConfig(t *testing.T, path, endpoint, token string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"endpoint": endpoint, "headers": map[string]string{"Authorization": token, "X-Extra": "forwarded"}})
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, data)
}

func writeConfig(t *testing.T, path string, data []byte) {
	t.Helper()
	err := os.WriteFile(path+".tmp", data, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Rename(path+".tmp", path)
	if err != nil {
		t.Fatal(err)
	}
}

func TestConfigFilePublicationAndRotation(t *testing.T) {
	client, path := fileClient(t)
	t.Setenv("RUNTIME_CACHE_CONFIG_FILE", "changed-after-construction")
	// Construction is valid before the runtime publishes its first credential.
	_, err := client.Get(t.Context(), "key", nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpublished: %v", err)
	}
	makeServer := func(token, prefix string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != token || !strings.HasPrefix(r.URL.Path, prefix) {
				t.Errorf("mixed configuration: %s", r.URL.Path)
			}
			for name, value := range map[string]string{"X-Extra": "forwarded", "X-Vercel-Internal-Sc-Client-Origin": "RUNTIME_CACHE", "X-Vercel-Internal-Sc-Client-Name": "RUNTIME_CACHE"} {
				if r.Header.Get(name) != value {
					t.Errorf("header %s = %q", name, r.Header.Get(name))
				}
			}
			if strings.HasSuffix(r.URL.Path, "/revalidate") && r.URL.Query().Get("tags") != "tag" {
				t.Error("missing revalidation query")
			}
			w.Header().Set("X-Vercel-Cache-State", "fresh")
			_, _ = io.WriteString(w, `42`)
		}))
	}
	first := makeServer("Bearer first", "/first/")
	defer first.Close()
	second := makeServer("Bearer second", "/second/")
	defer second.Close()
	// Every operation must resolve the file, including tag expiration.
	operations := []func() error{
		func() error { _, getErr := client.Get(t.Context(), "key", nil); return getErr },
		func() error { return client.Set(t.Context(), "key", 42, nil) },
		func() error { return client.Delete(t.Context(), "key", nil) },
		func() error { return client.ExpireTag(t.Context(), []string{"tag"}, nil) },
	}
	for _, operation := range operations {
		publishConfig(t, path, first.URL+"/first", "Bearer first")
		err = operation()
		if err != nil {
			t.Fatal(err)
		}
		publishConfig(t, path, second.URL+"/second/", "Bearer second")
		err = operation()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Readers must use endpoint and headers from one atomic publication.
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			for range 20 {
				_, readErr := client.Get(t.Context(), "key", nil)
				if readErr != nil {
					t.Error(readErr)
				}
			}
		})
	}
	for range 20 {
		publishConfig(t, path, first.URL+"/first/", "Bearer first")
		publishConfig(t, path, second.URL+"/second/", "Bearer second")
	}
	wg.Wait()
	// Do not keep using an old credential when the file becomes unavailable.
	err = os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}
	err = client.Delete(t.Context(), "key", nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed: %v", err)
	}
	publishConfig(t, path, first.URL+"/first/", "Bearer first")
	err = client.Delete(t.Context(), "key", nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestConfigFileInvalidContent(t *testing.T) {
	client, path := fileClient(t)
	for _, content := range []string{
		`not-json`, `null`, `[]`, `{}`, `{"endpoint":42,"headers":{}}`,
		`{"endpoint":"https://user:secret@example.com","headers":{}}`,
		`{"endpoint":"https://example.com","headers":null}`,
		`{"endpoint":"https://example.com","headers":{"Authorization":null}}`,
		`{"endpoint":"https://example.com","headers":{"Authorization":"secret\r\n"}}`,
		`{"endpoint":"https://example.com","headers":{}} {}`,
	} {
		writeConfig(t, path, []byte(content))
		_, err := client.Get(t.Context(), "key", nil)
		var validation *ValidationError
		if !errors.As(err, &validation) || !strings.HasPrefix(validation.Parameter, "RUNTIME_CACHE_CONFIG_FILE") {
			t.Fatalf("%s: %v", content, err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("error contains credential")
		}
	}
	// A valid empty header object is accepted, as with environment configuration.
	writeConfig(t, path, []byte(`{"endpoint":"https://example.com","headers":{}}`))
	_, err := client.connection()
	if err != nil {
		t.Fatal(err)
	}
}
