package benchmark_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vercel/vercel-go/functions"
	"github.com/vercel/vercel-go/globalconfig"
)

type fixture struct {
	managed  *globalconfig.Client
	http     *globalconfig.Client
	metrics  atomic.Int64
	requests atomic.Int64
	ends     chan error
}

type rejectTransport struct{ requests *atomic.Int64 }

func (t rejectTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.requests.Add(1)
	return nil, errors.New("unexpected managed HTTP request")
}

var (
	fixtureOnce sync.Once
	shared      *fixture
	errSetup    error
	dir         string
	listener    net.Listener
	server      *httptest.Server
)

func TestMain(m *testing.M) {
	code := m.Run()
	if listener != nil {
		_ = listener.Close()
	}
	if server != nil {
		server.Close()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

func benchmarkFixture(tb testing.TB) *fixture {
	tb.Helper()
	fixtureOnce.Do(func() { shared, errSetup = setupFixture() })
	if errSetup != nil {
		tb.Fatal(errSetup)
	}
	return shared
}

func setupFixture() (*fixture, error) {
	f := &fixture{ends: make(chan error, 1)}
	var err error
	dir, err = os.MkdirTemp("/tmp", "gcfg-bench-") //nolint:usetesting // The IPC connection is process-wide.
	if err != nil {
		return nil, fmt.Errorf("create fixture directory: %w", err)
	}
	err = os.Mkdir(filepath.Join(dir, "global-config"), 0700)
	if err != nil {
		return nil, fmt.Errorf("create snapshot directory: %w", err)
	}
	err = os.WriteFile(filepath.Join(dir, "global-config", "ecfg_bench.json"), []byte(`{"digest":"bench","updatedAt":100000,"items":{"x":"value"}}`), 0600)
	if err != nil {
		return nil, fmt.Errorf("write snapshot: %w", err)
	}
	path := filepath.Join(dir, "ipc")
	listener, err = (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on IPC: %w", err)
	}
	go f.drain(listener)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.requests.Add(1)
		_, _ = io.WriteString(w, `"value"`)
	}))
	for key, value := range map[string]string{
		"VERCEL": "1", "VERCEL_TEAM_ID": "", "NODE_ENV": "production",
		"VERCEL_RUNTIME_FEATURES": "request-end", "VERCEL_IPC_PATH": path,
		"VERCEL_SNAPSHOTS_DIR": dir,
		"GLOBAL_CONFIG":        "https://edge-config.vercel.com/ecfg_bench?token=synthetic-token",
	} {
		err = os.Setenv(key, value)
		if err != nil {
			return nil, fmt.Errorf("set environment: %w", err)
		}
	}
	f.managed, err = globalconfig.NewFromEnv(&globalconfig.ClientOptions{
		HTTPClient: &http.Client{Transport: rejectTransport{requests: &f.requests}},
	})
	if err != nil {
		return nil, fmt.Errorf("create managed client: %w", err)
	}
	f.http, err = globalconfig.NewFromConnectionString(server.URL+"/ecfg_bench?token=synthetic-token", nil)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	return f, nil
}

func (f *fixture) drain(listener net.Listener) {
	conn, err := listener.Accept()
	if err != nil {
		f.ends <- err
		return
	}
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		data, readErr := reader.ReadBytes(0)
		if readErr != nil {
			f.ends <- readErr
			return
		}
		var message struct {
			Type    string `json:"type"`
			Payload struct {
				Type string `json:"type"`
			} `json:"payload"`
		}
		err = json.Unmarshal(data[:len(data)-1], &message)
		if err != nil {
			f.ends <- err
			return
		}
		switch {
		case message.Type == "metric" && message.Payload.Type == "edge-config-metric":
			f.metrics.Add(1)
		case message.Type == "end":
			f.ends <- nil
		default:
			f.ends <- fmt.Errorf("unexpected IPC message type %q", message.Type)
			return
		}
	}
}

func (f *fixture) invoke(tb testing.TB, run func(context.Context)) {
	tb.Helper()
	h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { run(r.Context()) }))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	req.Header.Set("X-Vercel-Internal-Invocation-Id", "bench")
	req.Header.Set("X-Vercel-Internal-Request-Id", "1")
	req.Header.Set("X-Vercel-Owner-Id", "team_bench")
	req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_bench=100000")
	h.ServeHTTP(httptest.NewRecorder(), req)
	select {
	case err := <-f.ends:
		if err != nil {
			tb.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		tb.Fatal("timed out draining IPC")
	}
}

func (f *fixture) read(ctx context.Context, tb testing.TB, managed bool) {
	tb.Helper()
	client := f.http
	if managed {
		client = f.managed
	}
	result, err := client.Get(ctx, "x", nil)
	if err != nil || string(result.Data) != `"value"` {
		tb.Fatalf("Get = %v, %v", result, err)
	}
}

func (f *fixture) waitMetrics(tb testing.TB, want int64) {
	tb.Helper()
	if got := f.metrics.Load(); got != want {
		tb.Fatalf("metrics = %d, want %d", got, want)
	}
}

func TestBenchmarkPaths(t *testing.T) {
	f := benchmarkFixture(t)
	for _, tc := range []struct {
		name        string
		managed     bool
		wantMetrics int64
		wantHTTP    int64
	}{
		{"managed", true, 3, 0},
		{"http", false, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeMetrics, beforeHTTP := f.metrics.Load(), f.requests.Load()
			f.invoke(t, func(ctx context.Context) {
				for range 3 {
					f.read(ctx, t, tc.managed)
				}
			})
			f.waitMetrics(t, beforeMetrics+tc.wantMetrics)
			if got := f.requests.Load() - beforeHTTP; got != tc.wantHTTP {
				t.Fatalf("HTTP requests = %d, want %d", got, tc.wantHTTP)
			}
		})
	}
}

func BenchmarkWarmGet(b *testing.B) {
	f := benchmarkFixture(b)
	for _, managed := range []bool{true, false} {
		f.invoke(b, func(ctx context.Context) { f.read(ctx, b, managed) })
	}
	for _, tc := range []struct {
		name    string
		managed bool
	}{{"managed-reporting", true}, {"local-http", false}} {
		b.Run(tc.name, func(b *testing.B) {
			beforeMetrics, beforeHTTP := f.metrics.Load(), f.requests.Load()
			f.invoke(b, func(ctx context.Context) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					f.read(ctx, b, tc.managed)
				}
				b.StopTimer()
			})
			wantMetrics, wantHTTP := int64(0), int64(0)
			if tc.managed {
				wantMetrics = int64(b.N)
			} else {
				wantHTTP = int64(b.N)
			}
			if got := f.metrics.Load() - beforeMetrics; got != wantMetrics {
				b.Fatalf("metrics = %d, want %d", got, wantMetrics)
			}
			if got := f.requests.Load() - beforeHTTP; got != wantHTTP {
				b.Fatalf("HTTP requests = %d, want %d", got, wantHTTP)
			}
			b.ReportMetric(float64(wantMetrics)/float64(b.N), "metrics/op")
			b.ReportMetric(float64(wantHTTP)/float64(b.N), "http-requests/op")
		})
	}
}
