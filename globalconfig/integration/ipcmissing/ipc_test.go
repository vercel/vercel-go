package ipcmissing_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vercel/vercel-go/functions"
	"github.com/vercel/vercel-go/globalconfig"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMissingReportingUsesHTTP(t *testing.T) {
	t.Setenv("VERCEL", "1")
	t.Setenv("VERCEL_TEAM_ID", "")
	t.Setenv("NODE_ENV", "production")
	t.Setenv("VERCEL_RUNTIME_FEATURES", "request-end")
	t.Setenv("VERCEL_IPC_PATH", "")
	t.Setenv("GLOBAL_CONFIG", "https://edge-config.vercel.com/ecfg_abc?token=synthetic-token")
	dir := t.TempDir()
	t.Setenv("VERCEL_SNAPSHOTS_DIR", dir)
	err := os.Mkdir(filepath.Join(dir, "global-config"), 0700)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "global-config", "ecfg_abc.json"), []byte(`{"digest":"d","updatedAt":100000,"items":{"x":"local"}}`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	tr := transportFunc(func(r *http.Request) (*http.Response, error) {
		count++
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`"http"`)), Request: r}, nil
	})
	client, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
	if err != nil {
		t.Fatal(err)
	}
	h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, getErr := client.Get(r.Context(), "x", nil)
		if getErr != nil || string(got.Data) != `"http"` {
			t.Errorf("Get = %s, %v", got.Data, getErr)
		}
	}))
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
	req.Header.Set("X-Vercel-Internal-Invocation-Id", "unavailable")
	req.Header.Set("X-Vercel-Internal-Request-Id", "1")
	req.Header.Set("X-Vercel-Owner-Id", "team_abc")
	req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=100000")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if count != 1 {
		t.Errorf("public calls = %d, want 1", count)
	}
}
