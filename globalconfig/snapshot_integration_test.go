package globalconfig_test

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vercel/vercel-go/functions"
	"github.com/vercel/vercel-go/globalconfig"
)

type waiterContext struct {
	context.Context //nolint:containedctx // Observes when the public read starts waiting on this context.

	once    sync.Once
	waiting chan struct{}
}

func (c *waiterContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

var runtimePeer struct {
	once     sync.Once
	dir      string
	listener net.Listener
	messages chan map[string]any
	err      error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if runtimePeer.listener != nil {
		_ = runtimePeer.listener.Close()
	}
	if runtimePeer.dir != "" {
		_ = os.RemoveAll(runtimePeer.dir)
	}
	os.Exit(code)
}

func nextMessage(t *testing.T, messages <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case msg := <-messages:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runtime message")
		return nil
	}
}

func TestManagedSnapshot(t *testing.T) {
	runtimePeer.once.Do(func() {
		runtimePeer.dir, runtimePeer.err = os.MkdirTemp("/tmp", "gcfg-ipc-") //nolint:usetesting // The process-wide connection must outlive repeated tests.
		if runtimePeer.err != nil {
			return
		}
		runtimePeer.listener, runtimePeer.err = (&net.ListenConfig{}).Listen(context.Background(), "unix", filepath.Join(runtimePeer.dir, "ipc"))
		if runtimePeer.err != nil {
			return
		}
		runtimePeer.messages = make(chan map[string]any, 100)
		go func() {
			conn, acceptErr := runtimePeer.listener.Accept()
			if acceptErr != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			reader := bufio.NewReader(conn)
			for {
				data, readErr := reader.ReadBytes(0)
				if readErr != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(data[:len(data)-1], &msg) == nil {
					runtimePeer.messages <- msg
				}
			}
		}()
	})
	if runtimePeer.err != nil {
		t.Fatal(runtimePeer.err)
	}
	messages := runtimePeer.messages
	t.Setenv("VERCEL_IPC_PATH", filepath.Join(runtimePeer.dir, "ipc"))
	t.Setenv("VERCEL_RUNTIME_FEATURES", "request-end")
	t.Setenv("VERCEL", "1")
	t.Setenv("VERCEL_TEAM_ID", "")
	t.Setenv("NODE_ENV", "production")
	t.Setenv("GLOBAL_CONFIG", "https://edge-config.vercel.com/ecfg_abc?token=synthetic-token")
	dir := t.TempDir()
	t.Setenv("VERCEL_SNAPSHOTS_DIR", dir)
	err := os.MkdirAll(filepath.Join(dir, "global-config"), 0700)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, "global-config", "ecfg_abc.json"), []byte(`{"version":1,"digest":"d1","updatedAt":100000,"items":{"x":{"value":1},"null":null}}`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, r.URL.String())
		mu.Unlock()
		if r.URL.Path == "/embedded" {
			if r.URL.String() != "https://edge-config.vercel.com/embedded" || r.Header.Get("X-Edge-Config-Id") != "ecfg_abc" || r.Header.Get("X-Edge-Config-Owner") != "team_abc" || r.Header.Get("X-Edge-Config-Token") != "synthetic-token" || r.Header.Get("X-Edge-Config-Min-Updated-At") != "110000" {
				t.Errorf("bad refresh request %s", r.URL.String())
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"digest":"d2","updatedAt":110000,"items":{"x":{"value":2}}}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`"http"`)), Request: r}, nil
	})
	client, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	withoutHandler, err := client.Get(context.Background(), "x", nil)
	if err != nil || string(withoutHandler.Data) != `"http"` {
		t.Errorf("without Handler = %s, %v", withoutHandler.Data, err)
	}
	mu.Lock()
	requests = nil
	mu.Unlock()
	handler := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		result, getErr := client.Get(r.Context(), "x", nil)
		if getErr != nil || string(result.Data) != `{"value":1}` {
			t.Errorf("Get = %s, %v", result.Data, getErr)
		}
		result.Data[0] = 'X'
		all, allErr := client.GetAll(r.Context(), nil, nil)
		if allErr != nil || string(all.Items["x"]) != `{"value":1}` || string(all.Items["null"]) != `null` {
			t.Errorf("GetAll = %v, %v", all.Items, allErr)
		}
		all.Items["x"][0] = 'X'
		has, hasErr := client.Has(r.Context(), "missing", nil)
		if hasErr != nil || has.Exists {
			t.Errorf("Has = %v, %v", has, hasErr)
		}
		digest, digestErr := client.Digest(r.Context(), nil)
		if digestErr != nil || digest.Digest != "d1" {
			t.Errorf("Digest = %v, %v", digest, digestErr)
		}
		null, nullErr := client.Get(r.Context(), "null", nil)
		if nullErr != nil || string(null.Data) != "null" {
			t.Errorf("null Get = %s, %v", null.Data, nullErr)
		}
		_, missingErr := client.Get(r.Context(), "missing", nil)
		if !errors.Is(missingErr, globalconfig.ErrNotFound) {
			t.Errorf("missing Get = %v", missingErr)
		}
		empty, emptyErr := client.GetAll(r.Context(), []string{" "}, nil)
		if emptyErr != nil || len(empty.Items) != 0 {
			t.Errorf("empty GetAll = %v, %v", empty.Items, emptyErr)
		}
		_, emptyErr = client.Get(r.Context(), " ", nil)
		if !errors.Is(emptyErr, globalconfig.ErrNotFound) {
			t.Errorf("empty Get = %v", emptyErr)
		}
		emptyHas, emptyErr := client.Has(r.Context(), " ", nil)
		if emptyErr != nil || emptyHas.Exists {
			t.Errorf("empty Has = %v, %v", emptyHas, emptyErr)
		}
	}))
	req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
	req.Header.Set("X-Vercel-Internal-Invocation-Id", "inv-1")
	req.Header.Set("X-Vercel-Internal-Request-Id", "1")
	req.Header.Set("X-Vercel-Owner-Id", "team_abc")
	req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=100000")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	mu.Lock()
	count := len(requests)
	mu.Unlock()
	if count != 0 {
		t.Errorf("unexpected HTTP requests: %d", count)
	}
	first := nextMessage(t, messages)
	if first["type"] != "metric" {
		t.Errorf("first message = %v, want metric", first["type"])
		return
	}
	payload, ok := first["payload"].(map[string]any)
	if !ok {
		t.Fatalf("metric payload = %#v", first)
	}
	contextFields, ok := payload["context"].(map[string]any)
	if !ok || contextFields["invocationId"] != "inv-1" || contextFields["requestId"] != float64(1) || payload["type"] != "edge-config-metric" {
		t.Errorf("metric attribution = %#v", payload)
	}
	fields, ok := payload["payload"].(map[string]any)
	if !ok || fields["edgeConfigId"] != "ecfg_abc" || fields["edgeConfigDigest"] != "d1" || fields["source"] != "go" || !strings.HasPrefix(fmt.Sprint(fields["edgeConfigRequestId"]), "ecfg:req:") {
		t.Errorf("metric fields = %#v", payload)
	}
	if strings.Contains(fmt.Sprint(first), "synthetic-token") {
		t.Error("metric exposed credential")
	}
	readIDs := map[any]bool{fields["edgeConfigRequestId"]: true}
	for range 5 {
		message := nextMessage(t, messages)
		if message["type"] != "metric" {
			t.Fatalf("message = %v, want metric", message["type"])
		}
		p, valid := message["payload"].(map[string]any)
		if !valid {
			t.Fatalf("bad metric payload: %#v", message)
		}
		f, valid := p["payload"].(map[string]any)
		if !valid {
			t.Fatalf("bad metric fields: %#v", message)
		}
		id, valid := f["edgeConfigRequestId"].(string)
		if !valid || !strings.HasPrefix(id, "ecfg:req:") || readIDs[id] || f["edgeConfigDigest"] != "d1" {
			t.Errorf("bad or duplicate read metric: %#v", f)
		}
		readIDs[id] = true
	}
	second := nextMessage(t, messages)
	if second["type"] != "end" {
		t.Errorf("last message = %v, want end", second["type"])
	}

	refreshHandler := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		result, getErr := client.Get(r.Context(), "x", nil)
		if getErr != nil || string(result.Data) != `{"value":2}` {
			t.Errorf("blocking refresh Get = %s, %v", result.Data, getErr)
		}
	}))
	req = httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
	req.Header.Set("X-Vercel-Internal-Invocation-Id", "inv-2")
	req.Header.Set("X-Vercel-Internal-Request-Id", "2")
	req.Header.Set("X-Vercel-Owner-Id", "team_abc")
	req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=110000")
	refreshHandler.ServeHTTP(httptest.NewRecorder(), req)
	mu.Lock()
	count = len(requests)
	mu.Unlock()
	if count != 1 {
		t.Errorf("refresh HTTP requests: %d, want 1", count)
	}
	metric := nextMessage(t, messages)
	if metric["type"] != "metric" {
		t.Errorf("refresh first message = %v", metric["type"])
	}
	end := nextMessage(t, messages)
	if end["type"] != "end" {
		t.Errorf("refresh last message = %v", end["type"])
	}

	explicit, err := globalconfig.NewFromConnectionString("https://edge-config.vercel.com/ecfg_abc?token=synthetic-token", &globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VERCEL_TEAM_ID", "team_other")
	mismatched, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VERCEL_TEAM_ID", "")
	t.Setenv("GLOBAL_CONFIG", "http://127.0.0.1/ecfg_abc?token=synthetic-token")
	external, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GLOBAL_CONFIG", "https://edge-config.vercel.com/ecfg_abc?token=synthetic-token")
	t.Setenv("VERCEL", "")
	outside, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("VERCEL", "1")
	for _, tc := range []struct {
		name           string
		client         *globalconfig.Client
		owner, version string
		options        *globalconfig.ReadOptions
	}{
		{"explicit", explicit, "team_abc", "ecfg_abc=110000", nil},
		{"external endpoint", external, "team_abc", "ecfg_abc=110000", nil},
		{"outside Vercel", outside, "team_abc", "ecfg_abc=110000", nil},
		{"malformed version", client, "team_abc", "ecfg_abc=bad", nil},
		{"malformed owner", client, "invalid owner", "ecfg_abc=110000", nil},
		{"missing owner", client, "", "ecfg_abc=110000", nil},
		{"missing version", client, "team_abc", "", nil},
		{"different config", client, "team_abc", "ecfg_other=110000", nil},
		{"different owner", client, "team_other", "ecfg_abc=110000", nil},
		{"environment team mismatch", mismatched, "team_abc", "ecfg_abc=110000", nil},
		{"consistent", client, "team_abc", "ecfg_abc=110000", &globalconfig.ReadOptions{ConsistentRead: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, getErr := tc.client.Get(r.Context(), "x", tc.options)
				if getErr != nil || string(got.Data) != `"http"` {
					t.Errorf("fallback = %s, %v", got.Data, getErr)
				}
			}))
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "fallback")
			req.Header.Set("X-Vercel-Internal-Request-Id", "3")
			if tc.owner != "" {
				req.Header.Set("X-Vercel-Owner-Id", tc.owner)
			}
			if tc.version != "" {
				req.Header.Set("X-Vercel-Edge-Config-Versions", tc.version)
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			if msg := nextMessage(t, messages); msg["type"] != "end" {
				t.Errorf("fallback emitted %v", msg["type"])
			}
		})
	}

	t.Setenv("VERCEL_TEAM_ID", "")
	t.Setenv("VERCEL_SNAPSHOTS_DIR", t.TempDir())
	started, release := make(chan struct{}), make(chan struct{})
	coldTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `"http"`
		if r.URL.Path == "/embedded" {
			close(started)
			<-release
			body = `{"digest":"warm","updatedAt":100000,"items":{"x":"warm"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	cold, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: coldTransport}})
	if err != nil {
		t.Fatal(err)
	}
	invokeCold := func(want string) {
		t.Helper()
		h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got, getErr := cold.Get(r.Context(), "x", nil)
			if getErr != nil || string(got.Data) != want {
				t.Errorf("cold/warm Get = %s, %v, want %s", got.Data, getErr, want)
			}
		}))
		req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
		req.Header.Set("X-Vercel-Internal-Invocation-Id", "cold")
		req.Header.Set("X-Vercel-Internal-Request-Id", "4")
		req.Header.Set("X-Vercel-Owner-Id", "team_abc")
		req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=100000")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	invokeCold(`"http"`)
	<-started
	close(release)
	if msg := nextMessage(t, messages); msg["type"] != "end" {
		t.Errorf("cold emitted %v", msg["type"])
	}
	invokeCold(`"warm"`)
	if msg := nextMessage(t, messages); msg["type"] != "metric" {
		t.Errorf("warm emitted %v", msg["type"])
	}
	if msg := nextMessage(t, messages); msg["type"] != "end" {
		t.Errorf("warm end = %v", msg["type"])
	}

	t.Setenv("VERCEL_SNAPSHOTS_DIR", dir)
	for _, tc := range []struct {
		version        string
		refresh, block bool
	}{
		{"99999", false, false}, {"100000", false, false}, {"100001", true, false},
		{"109999", true, false}, {"110000", true, true}, {"110001", true, true},
	} {
		t.Run("version-"+tc.version, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/embedded" {
					t.Errorf("unexpected public request: %s", r.URL.Path)
				}
				close(started)
				<-release
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"digest":"new","updatedAt":110001,"items":{"x":"new"}}`)), Request: r}, nil
			})
			c, newErr := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
			if newErr != nil {
				t.Fatal(newErr)
			}
			done := make(chan string, 1)
			h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, getErr := c.Get(r.Context(), "x", nil)
				if getErr != nil {
					t.Errorf("version Get: %v", getErr)
				}
				done <- string(got.Data)
			}))
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "version")
			req.Header.Set("X-Vercel-Internal-Request-Id", "5")
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc="+tc.version)
			go h.ServeHTTP(httptest.NewRecorder(), req)
			if tc.refresh {
				<-started
				if tc.block {
					select {
					case result := <-done:
						t.Errorf("blocking read returned before refresh: %s", result)
					default:
					}
				}
			}
			if !tc.block {
				if got := <-done; got != `{"value":1}` {
					t.Errorf("old value = %s", got)
				}
			}
			if tc.refresh {
				close(release)
			}
			if tc.block {
				if got := <-done; got != `"new"` {
					t.Errorf("new value = %s", got)
				}
			}
			if msg := nextMessage(t, messages); msg["type"] != "metric" {
				t.Errorf("version metric = %v", msg["type"])
			}
			if msg := nextMessage(t, messages); msg["type"] != "end" {
				t.Errorf("version end = %v", msg["type"])
			}
		})
	}

	for _, tc := range []struct {
		name, data, kind string
		flags            bool
	}{
		{"missing", "", "missing", false},
		{"wrong id", `{"digest":"d","updatedAt":1,"items":{}}`, "wrong", false},
		{"malformed", `{`, "file", false},
		{"missing digest", `{"updatedAt":1,"items":{}}`, "file", false},
		{"null version", `{"version":null,"digest":"d","updatedAt":1,"items":{}}`, "file", false},
		{"bad version", `{"version":2,"digest":"d","updatedAt":1,"items":{}}`, "file", false},
		{"bad timestamp", `{"digest":"d","updatedAt":0,"items":{}}`, "file", false},
		{"null items", `{"digest":"d","updatedAt":1,"items":null}`, "file", false},
		{"oversize", strings.Repeat(" ", 5*1024*1024+1), "file", false},
		{"symlink file", `{"digest":"d","updatedAt":100000,"items":{"x":"bad"}}`, "symlink", false},
		{"symlink directory", `{"digest":"d","updatedAt":100000,"items":{"x":"bad"}}`, "symlink-dir", false},
		{"flags", `{"purpose":"flags","digest":"d","updatedAt":100000,"items":{"x":"bad"}}`, "file", true},
	} {
		t.Run("seed-"+tc.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("VERCEL_SNAPSHOTS_DIR", base)
			seedDir := filepath.Join(base, "global-config")
			if tc.kind == "symlink-dir" {
				realDir := t.TempDir()
				linkErr := os.Symlink(realDir, seedDir)
				if linkErr != nil {
					t.Fatal(linkErr)
				}
				seedDir = realDir
			} else {
				mkdirErr := os.Mkdir(seedDir, 0700)
				if mkdirErr != nil {
					t.Fatal(mkdirErr)
				}
			}
			if tc.kind != "missing" {
				name := "ecfg_abc.json"
				if tc.kind == "wrong" {
					name = "ecfg_other.json"
				}
				if tc.kind == "symlink" {
					name = "target.json"
				}
				writeErr := os.WriteFile(filepath.Join(seedDir, name), []byte(tc.data), 0600)
				if writeErr != nil {
					t.Fatal(writeErr)
				}
				if tc.kind == "symlink" {
					linkErr := os.Symlink(name, filepath.Join(seedDir, "ecfg_abc.json"))
					if linkErr != nil {
						t.Fatal(linkErr)
					}
				}
			}
			var embedded atomic.Int32
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := `"http"`
				if r.URL.Path == "/embedded" {
					embedded.Add(1)
					body = `{"digest":"new","updatedAt":100000,"items":{"x":"new"}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			c, newErr := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
			if newErr != nil {
				t.Fatal(newErr)
			}
			h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, getErr := c.Get(r.Context(), "x", nil)
				if getErr != nil || string(got.Data) != `"http"` {
					t.Errorf("bad seed fallback = %s, %v", got.Data, getErr)
				}
			}))
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "seed")
			req.Header.Set("X-Vercel-Internal-Request-Id", "6")
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=100000")
			h.ServeHTTP(httptest.NewRecorder(), req)
			if msg := nextMessage(t, messages); msg["type"] != "end" {
				t.Errorf("bad seed emitted %v", msg["type"])
			}
			want := int32(1)
			if tc.flags {
				want = 0
			}
			if got := embedded.Load(); got != want {
				t.Errorf("warm-ups = %d, want %d", got, want)
			}
		})
	}

	t.Setenv("VERCEL_SNAPSHOTS_DIR", dir)
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		fail, revoked bool
	}{
		{"outage", 0, "", true, false},
		{"server error", http.StatusServiceUnavailable, "", false, false},
		{"below minimum", http.StatusOK, `{"digest":"old","updatedAt":109999,"items":{"x":"wrong"}}`, false, false},
		{"unauthorized", http.StatusForbidden, "", false, true},
		{"flags refresh", http.StatusOK, `{"purpose":"flags","digest":"d","updatedAt":110000,"items":{}}`, false, true},
	} {
		t.Run("refresh-"+tc.name, func(t *testing.T) {
			var public atomic.Int32
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/embedded" {
					public.Add(1)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`"http"`)), Request: r}, nil
				}
				if tc.fail {
					return nil, errors.New("synthetic outage")
				}
				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			})
			c, newErr := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
			if newErr != nil {
				t.Fatal(newErr)
			}
			h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, getErr := c.Get(r.Context(), "x", nil)
				want := `{"value":1}`
				if tc.revoked {
					want = `"http"`
				}
				if getErr != nil || string(got.Data) != want {
					t.Errorf("refresh result = %s, %v; want %s", got.Data, getErr, want)
				}
			}))
			req := httptest.NewRequestWithContext(context.Background(), "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "error")
			req.Header.Set("X-Vercel-Internal-Request-Id", "7")
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=110000")
			h.ServeHTTP(httptest.NewRecorder(), req)
			if !tc.revoked {
				if msg := nextMessage(t, messages); msg["type"] != "metric" {
					t.Errorf("stale metric = %v", msg["type"])
				}
			}
			if msg := nextMessage(t, messages); msg["type"] != "end" {
				t.Errorf("end = %v", msg["type"])
			}
			wantPublic := int32(0)
			if tc.revoked {
				wantPublic = 1
			}
			if got := public.Load(); got != wantPublic {
				t.Errorf("public requests = %d, want %d", got, wantPublic)
			}
		})
	}

	t.Run("overlapping requests and cancellation", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		var refreshes atomic.Int32
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/embedded" {
				t.Errorf("unexpected fallback: %s", r.URL.Path)
			}
			if refreshes.Add(1) == 1 {
				close(started)
			}
			<-release
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"digest":"shared","updatedAt":110000,"items":{"x":"new"}}`)), Request: r}, nil
		})
		c, newErr := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
		if newErr != nil {
			t.Fatal(newErr)
		}
		type result struct {
			value string
			err   error
		}
		results := make(chan result, 3)
		entered := make(chan struct{}, 3)
		h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			got, getErr := c.Get(r.Context(), "x", nil)
			results <- result{string(got.Data), getErr}
		}))
		request := func(ctx context.Context, id string) *http.Request {
			req := httptest.NewRequestWithContext(ctx, "GET", "/", nil)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "concurrent-"+id)
			req.Header.Set("X-Vercel-Internal-Request-Id", id)
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc=110000")
			return req
		}
		go h.ServeHTTP(httptest.NewRecorder(), request(context.Background(), "10"))
		<-entered
		<-started
		cancelCtx, cancel := context.WithCancel(context.Background())
		go h.ServeHTTP(httptest.NewRecorder(), request(cancelCtx, "11"))
		<-entered
		cancel()
		canceled := <-results
		if !errors.Is(canceled.err, context.Canceled) {
			t.Errorf("canceled waiter = %v", canceled.err)
		}
		if msg := nextMessage(t, messages); msg["type"] != "end" {
			t.Errorf("canceled waiter emitted %v", msg["type"])
		}
		go h.ServeHTTP(httptest.NewRecorder(), request(context.Background(), "12"))
		<-entered
		close(release)
		for range 2 {
			got := <-results
			if got.err != nil || got.value != `"new"` {
				t.Errorf("concurrent Get = %s, %v", got.value, got.err)
			}
		}
		seenMetric := map[float64]bool{}
		for range 4 {
			msg := nextMessage(t, messages)
			payload, ok := msg["payload"].(map[string]any)
			if !ok {
				t.Fatalf("bad lifecycle packet: %#v", msg)
			}
			ctx, ok := payload["context"].(map[string]any)
			if !ok {
				t.Fatalf("bad lifecycle context: %#v", msg)
			}
			id, ok := ctx["requestId"].(float64)
			if !ok || id != 10 && id != 12 {
				t.Fatalf("bad request attribution: %#v", msg)
			}
			switch msg["type"] {
			case "metric":
				seenMetric[id] = true
			case "end":
				if !seenMetric[id] {
					t.Errorf("end before metric for %v", id)
				}
			default:
				t.Errorf("unexpected packet: %#v", msg)
			}
		}
		if len(seenMetric) != 2 || refreshes.Load() != 1 {
			t.Errorf("metrics = %v, refreshes = %d", seenMetric, refreshes.Load())
		}
	})

	t.Run("newer target during refresh", func(t *testing.T) {
		firstStarted, firstRelease := make(chan struct{}), make(chan struct{})
		secondStarted, secondRelease := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			var body string
			switch r.Header.Get("X-Edge-Config-Min-Updated-At") {
			case "110000":
				close(firstStarted)
				<-firstRelease
				body = `{"digest":"first","updatedAt":110000,"items":{"x":"first"}}`
			case "120000":
				close(secondStarted)
				<-secondRelease
				body = `{"digest":"second","updatedAt":120000,"items":{"x":"second"}}`
			default:
				t.Errorf("unexpected refresh target")
				body = `{}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		c, newErr := globalconfig.NewFromEnv(&globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: tr}})
		if newErr != nil {
			t.Fatal(newErr)
		}
		entered := make(chan string, 2)
		type result struct {
			id, value string
			err       error
		}
		results := make(chan result, 2)
		h := functions.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("Test-Id")
			entered <- id
			got, getErr := c.Get(r.Context(), "x", nil)
			results <- result{id, string(got.Data), getErr}
		}))
		request := func(ctx context.Context, id, version string) *http.Request {
			req := httptest.NewRequestWithContext(ctx, "GET", "/", nil)
			req.Header.Set("Test-Id", id)
			req.Header.Set("X-Vercel-Internal-Invocation-Id", "target-"+id)
			req.Header.Set("X-Vercel-Internal-Request-Id", id)
			req.Header.Set("X-Vercel-Owner-Id", "team_abc")
			req.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_abc="+version)
			return req
		}
		go h.ServeHTTP(httptest.NewRecorder(), request(context.Background(), "20", "110000"))
		<-entered
		<-firstStarted
		waiter := &waiterContext{Context: context.Background(), waiting: make(chan struct{})}
		go h.ServeHTTP(httptest.NewRecorder(), request(waiter, "21", "120000"))
		<-entered
		<-waiter.waiting
		close(firstRelease)
		<-secondStarted
		close(secondRelease)
		for range 2 {
			got := <-results
			if got.err != nil || got.id == "21" && got.value != `"second"` || got.id == "20" && got.value != `"first"` && got.value != `"second"` {
				t.Errorf("target read = %#v", got)
			}
		}
		for range 4 {
			nextMessage(t, messages)
		}
		if calls.Load() != 2 {
			t.Errorf("refresh requests = %d", calls.Load())
		}
	})
}
