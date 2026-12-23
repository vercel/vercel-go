package ipcfailure_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vercel/vercel-go/functions"
	"github.com/vercel/vercel-go/globalconfig"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var once sync.Once

func TestFailedReportingFallsBack(t *testing.T) {
	once.Do(func() {
		t.Setenv("VERCEL", "1")
		t.Setenv("VERCEL_TEAM_ID", "")
		t.Setenv("NODE_ENV", "production")
		t.Setenv("VERCEL_RUNTIME_FEATURES", "request-end")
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
		socketDir, err := os.MkdirTemp("/tmp", "gcfg-closed-") //nolint:usetesting // Unix socket paths have a short length limit.
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
		path := filepath.Join(socketDir, "ipc")
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		t.Setenv("VERCEL_IPC_PATH", path)
		closed := make(chan struct{})
		go func() {
			conn, acceptErr := listener.Accept()
			if acceptErr == nil {
				_ = conn.Close()
			}
			close(closed)
		}()
		var public atomic.Int32
		tr := transportFunc(func(r *http.Request) (*http.Response, error) {
			public.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`"http"`)), Request: r}, nil
		})
		client, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
		if err != nil {
			t.Fatal(err)
		}
		var result string
		h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-closed
			got, getErr := client.Get(r.Context(), "x", nil)
			if getErr != nil {
				t.Errorf("Get: %v", getErr)
			}
			result = string(got.Data)
		}))
		invoke := func() {
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "unavailable")
			req.Header.Set("X-Vercel-Internal-Request-Id", "1")
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=100000")
			h.ServeHTTP(httptest.NewRecorder(), req)
		}
		invoke()
		if result != `"local"` {
			t.Errorf("first read = %s, want local", result)
		}
		invoke()
		if result != `"http"` {
			t.Errorf("second read = %s, want HTTP", result)
		}
		if public.Load() != 1 {
			t.Errorf("public calls = %d, want 1", public.Load())
		}
	})
}
