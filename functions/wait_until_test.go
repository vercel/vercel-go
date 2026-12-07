package functions

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func platformRequest(ctx context.Context, path, invocationID string, requestID uint64) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.Header.Set(invocationIDHeader, invocationID)
	r.Header.Set(requestIDHeader, strconv.FormatUint(requestID, 10))
	return r
}

func serve(handler http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case value := <-ch:
		return value
	case <-time.After(frameTimeout):
		t.Fatal("timed out waiting for a value")
		panic("unreachable")
	}
}

// route sends requests to the handler registered for their path
func route(routes map[string]http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routes[r.URL.Path](w, r)
	})
}

func finish(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("done"))
}

func TestEndsRequestAfterHandlerReturnsWhenNoWorkWasScheduled(t *testing.T) {
	platform := startFakePlatform(t)
	handler := newHandler(http.HandlerFunc(finish), platform.client(t))

	w := serve(handler, platformRequest(t.Context(), "/", "inv_1", 42))

	if got := w.Header().Get(requestEndHeader); got != "1" {
		t.Fatalf("%s = %q; want 1", requestEndHeader, got)
	}
	if got := w.Body.String(); got != "done" {
		t.Fatalf("body = %q", got)
	}
	if got := platform.next(t); got.Type != "end" || got.invocationID() != "inv_1" || got.requestID() != 42 {
		t.Fatalf("frame = %+v; want end of inv_1 request 42", got)
	}
}

func TestHoldsEndUntilScheduledWorkFinishes(t *testing.T) {
	platform := startFakePlatform(t)
	release := make(chan struct{})
	handler := newHandler(route(map[string]http.HandlerFunc{
		"/work": func(w http.ResponseWriter, r *http.Request) {
			WaitUntil(r.Context(), func(context.Context) { <-release })
			finish(w, r)
		},
		"/plain": finish,
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/work", "inv_work", 1))
	serve(handler, platformRequest(t.Context(), "/plain", "inv_plain", 2))
	// A premature end for the first request would be written before the second,
	// because the handler goroutine writes an end before serve returns
	if got := platform.next(t); got.invocationID() != "inv_plain" {
		t.Fatalf("first frame = %+v; want the request without work", got)
	}

	close(release)
	if got := platform.next(t); got.invocationID() != "inv_work" || got.requestID() != 1 {
		t.Fatalf("frame after the work finished = %+v", got)
	}
}

func TestEndsOnlyAfterEveryTaskOfARequestFinishes(t *testing.T) {
	platform := startFakePlatform(t)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	handler := newHandler(route(map[string]http.HandlerFunc{
		"/work": func(w http.ResponseWriter, r *http.Request) {
			WaitUntil(r.Context(), func(context.Context) { <-releaseFirst })
			WaitUntil(r.Context(), func(context.Context) { <-releaseSecond })
			finish(w, r)
		},
		"/plain": finish,
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/work", "inv_work", 1))
	close(releaseFirst)
	serve(handler, platformRequest(t.Context(), "/plain", "inv_plain", 2))
	if got := platform.next(t); got.invocationID() != "inv_plain" {
		t.Fatalf("first frame = %+v; want the request without work", got)
	}

	close(releaseSecond)
	if got := platform.next(t); got.invocationID() != "inv_work" {
		t.Fatalf("frame after both tasks finished = %+v", got)
	}
}

func TestWorkScheduledByWorkKeepsTheRequestOpen(t *testing.T) {
	platform := startFakePlatform(t)
	releaseOuter := make(chan struct{})
	releaseInner := make(chan struct{})
	innerStarted := make(chan struct{})
	handler := newHandler(route(map[string]http.HandlerFunc{
		"/work": func(w http.ResponseWriter, r *http.Request) {
			WaitUntil(r.Context(), func(ctx context.Context) {
				<-releaseOuter
				WaitUntil(ctx, func(context.Context) {
					close(innerStarted)
					<-releaseInner
				})
			})
			finish(w, r)
		},
		"/plain": finish,
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/work", "inv_work", 1))
	close(releaseOuter)
	<-innerStarted
	serve(handler, platformRequest(t.Context(), "/plain", "inv_plain", 2))
	if got := platform.next(t); got.invocationID() != "inv_plain" {
		t.Fatalf("first frame = %+v; want the request without work", got)
	}

	close(releaseInner)
	if got := platform.next(t); got.invocationID() != "inv_work" {
		t.Fatalf("frame after the nested work finished = %+v", got)
	}
	serve(handler, platformRequest(t.Context(), "/plain", "inv_last", 3))
	if got := platform.next(t); got.invocationID() != "inv_last" {
		t.Fatalf("frame after the nested work's end = %+v; want a single end for the request", got)
	}
}

func TestEndsRequestWhenATaskPanics(t *testing.T) {
	silenceLogs(t)
	platform := startFakePlatform(t)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(context.Context) { panic("task failed") })
		finish(w, r)
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))

	if got := platform.next(t); got.invocationID() != "inv_1" {
		t.Fatalf("frame = %+v", got)
	}
}

func TestEndsRequestWhenTheHandlerPanics(t *testing.T) {
	platform := startFakePlatform(t)
	handler := newHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}), platform.client(t))

	recovered := func() (value any) {
		defer func() { value = recover() }()
		serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
		return nil
	}()

	err, ok := recovered.(error)
	if !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("panic = %v; want http.ErrAbortHandler to reach net/http", recovered)
	}
	if got := platform.next(t); got.invocationID() != "inv_1" {
		t.Fatalf("frame = %+v", got)
	}
}

func TestEndsRequestWhenTheHandlerPanicsWhileWorkIsScheduled(t *testing.T) {
	platform := startFakePlatform(t)
	release := make(chan struct{})
	handler := newHandler(route(map[string]http.HandlerFunc{
		"/work": func(_ http.ResponseWriter, r *http.Request) {
			WaitUntil(r.Context(), func(context.Context) { <-release })
			panic(http.ErrAbortHandler)
		},
		"/plain": finish,
	}), platform.client(t))

	func() {
		defer func() { _ = recover() }()
		serve(handler, platformRequest(t.Context(), "/work", "inv_work", 1))
	}()
	serve(handler, platformRequest(t.Context(), "/plain", "inv_plain", 2))
	if got := platform.next(t); got.invocationID() != "inv_plain" {
		t.Fatalf("first frame = %+v; want the request without work", got)
	}

	close(release)
	if got := platform.next(t); got.invocationID() != "inv_work" {
		t.Fatalf("frame after the work finished = %+v", got)
	}
}

func TestDoesNotMarkResponsesWithoutPlatformSupport(t *testing.T) {
	var ran bool
	noSupport := connectIPC(func(string) string { return "" }, dialIPC)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran = true
		finish(w, r)
	}), noSupport)

	w := serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))

	if !ran || w.Body.String() != "done" {
		t.Fatalf("handler ran = %v, body = %q", ran, w.Body.String())
	}
	if got := w.Header().Get(requestEndHeader); got != "" {
		t.Fatalf("%s = %q; want it unset", requestEndHeader, got)
	}
}

func TestDoesNotMarkRequestsWithoutAnInvocationAndRequestID(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
	}{
		{name: "no headers", headers: nil},
		{name: "missing invocation id", headers: map[string]string{requestIDHeader: "1"}},
		{name: "missing request id", headers: map[string]string{invocationIDHeader: "inv_bad"}},
		{name: "request id is not a number", headers: map[string]string{invocationIDHeader: "inv_bad", requestIDHeader: "abc"}},
		{name: "request id is negative", headers: map[string]string{invocationIDHeader: "inv_bad", requestIDHeader: "-1"}},
		{name: "request id overflows", headers: map[string]string{invocationIDHeader: "inv_bad", requestIDHeader: "18446744073709551616"}},
		{name: "request id does not fit 32 bits", headers: map[string]string{invocationIDHeader: "inv_bad", requestIDHeader: "4294967296"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform := startFakePlatform(t)
			handler := newHandler(http.HandlerFunc(finish), platform.client(t))
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			for name, value := range tt.headers {
				r.Header.Set(name, value)
			}

			w := serve(handler, r)

			if got := w.Header().Get(requestEndHeader); got != "" {
				t.Fatalf("%s = %q; want it unset", requestEndHeader, got)
			}
			// An end for the request above would be written before the next one's,
			// because the handler goroutine writes an end before serve returns
			serve(handler, platformRequest(t.Context(), "/", "inv_ok", 1))
			if got := platform.next(t); got.invocationID() != "inv_ok" {
				t.Fatalf("first frame = %+v; want only the valid request's end", got)
			}
		})
	}
}

func TestRemovesInternalHeadersBeforeTheHandlerRuns(t *testing.T) {
	platform := startFakePlatform(t)
	seen := make(chan http.Header, 1)
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
	}), platform.client(t))
	r := platformRequest(t.Context(), "/", "inv_1", 1)
	r.Header.Set(deadlineHeader, "2099-01-01T00:00:00Z")
	r.Header.Set("X-Real-IP", "192.0.2.1")
	r.Header.Set("X-Vercel-Internal-Other", "kept")

	serve(handler, r)

	headers := receive(t, seen)
	for _, name := range []string{invocationIDHeader, requestIDHeader, deadlineHeader} {
		if got := headers.Get(name); got != "" {
			t.Errorf("%s = %q; want it removed", name, got)
		}
	}
	if got := headers.Get("X-Real-IP"); got != "192.0.2.1" {
		t.Errorf("X-Real-IP = %q; want it kept", got)
	}
	if got := headers.Get("X-Vercel-Internal-Other"); got != "kept" {
		t.Errorf("X-Vercel-Internal-Other = %q; want it kept", got)
	}
}

func TestRemovesInternalHeadersWithoutPlatformSupport(t *testing.T) {
	seen := make(chan http.Header, 1)
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
	}), nil)
	r := platformRequest(t.Context(), "/", "inv_1", 1)
	r.Header.Set(deadlineHeader, "2099-01-01T00:00:00Z")

	serve(handler, r)

	headers := receive(t, seen)
	for _, name := range []string{invocationIDHeader, requestIDHeader, deadlineHeader} {
		if got := headers.Get(name); got != "" {
			t.Errorf("%s = %q; want it removed", name, got)
		}
	}
}

func TestTaskContextOutlivesTheRequestAndKeepsItsValues(t *testing.T) {
	type key struct{}
	platform := startFakePlatform(t)
	release := make(chan struct{})
	type result struct {
		err   error
		value any
	}
	seen := make(chan result, 1)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(ctx context.Context) {
			<-release
			seen <- result{err: ctx.Err(), value: ctx.Value(key{})}
		})
		finish(w, r)
	}), platform.client(t))
	requestCtx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "value"))

	serve(handler, platformRequest(requestCtx, "/", "inv_1", 1))
	cancel()
	close(release)

	got := receive(t, seen)
	if got.err != nil {
		t.Fatalf("task context error = %v after the request context was canceled; want nil", got.err)
	}
	if got.value != "value" {
		t.Fatalf("task context value = %v; want the request context's value", got.value)
	}
	platform.next(t)
}

func TestTaskContextIsCanceledWhenTheTaskReturns(t *testing.T) {
	seen := make(chan context.Context, 1)

	WaitUntil(t.Context(), func(ctx context.Context) { seen <- ctx })

	ctx := receive(t, seen)
	select {
	case <-ctx.Done():
	case <-time.After(frameTimeout):
		t.Fatal("task context was not canceled after the task returned")
	}
}

func TestTaskContextExpiresASecondBeforeTheInvocationDeadline(t *testing.T) {
	platform := startFakePlatform(t)
	type result struct {
		deadline time.Time
		ok       bool
		reported time.Time
		hasValue bool
	}
	seen := make(chan result, 1)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(ctx context.Context) {
			var got result
			got.deadline, got.ok = ctx.Deadline()
			got.reported, got.hasValue = Deadline(ctx)
			seen <- got
		})
		finish(w, r)
	}), platform.client(t))
	r := platformRequest(t.Context(), "/", "inv_1", 1)
	r.Header.Set(deadlineHeader, "2099-01-01T01:30:00.250+01:00")

	serve(handler, r)

	want := time.Date(2099, time.January, 1, 0, 30, 0, 250_000_000, time.UTC)
	got := receive(t, seen)
	if wantTask := want.Add(-time.Second); !got.ok || !got.deadline.Equal(wantTask) {
		t.Errorf("task context deadline = %v, %v; want %v", got.deadline, got.ok, wantTask)
	}
	if !got.hasValue || !got.reported.Equal(want) {
		t.Errorf("Deadline(task context) = %v, %v; want %v", got.reported, got.hasValue, want)
	}
	platform.next(t)
}

func TestReportsTheInvocationDeadlineWithoutChangingTheRequestContext(t *testing.T) {
	platform := startFakePlatform(t)
	type result struct {
		deadline    time.Time
		ok          bool
		ctxDeadline bool
	}
	seen := make(chan result, 1)
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var got result
		got.deadline, got.ok = Deadline(r.Context())
		_, got.ctxDeadline = r.Context().Deadline()
		seen <- got
	}), platform.client(t))
	r := platformRequest(t.Context(), "/", "inv_1", 1)
	r.Header.Set(deadlineHeader, "2099-01-01T00:00:00Z")

	serve(handler, r)

	want := time.Date(2099, time.January, 1, 0, 0, 0, 0, time.UTC)
	got := receive(t, seen)
	if !got.ok || !got.deadline.Equal(want) {
		t.Errorf("Deadline() = %v, %v; want %v", got.deadline, got.ok, want)
	}
	if got.ctxDeadline {
		t.Error("request context has a deadline; the invocation deadline must not change its cancellation")
	}
	platform.next(t)
}

func TestIgnoresTheDeadlineHeaderWithoutPlatformSupport(t *testing.T) {
	type result struct {
		handler bool
		task    bool
	}
	seen := make(chan result, 1)
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var got result
		_, got.handler = Deadline(r.Context())
		WaitUntil(r.Context(), func(ctx context.Context) {
			_, got.task = ctx.Deadline()
			seen <- got
		})
	}), nil)
	r := platformRequest(t.Context(), "/", "inv_1", 1)
	r.Header.Set(deadlineHeader, "2000-01-01T00:00:00Z")

	serve(handler, r)

	if got := receive(t, seen); got.handler || got.task {
		t.Fatalf("deadline in handler = %v, in task context = %v; want neither", got.handler, got.task)
	}
}

func TestIgnoresAnInvalidDeadline(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "empty", value: ""},
		{name: "not a timestamp", value: "tomorrow"},
		{name: "date only", value: "2099-01-01"},
		{name: "unix seconds", value: "4070908800"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform := startFakePlatform(t)
			type result struct{ handler, task bool }
			seen := make(chan result, 1)
			handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got result
				_, got.handler = Deadline(r.Context())
				WaitUntil(r.Context(), func(ctx context.Context) {
					_, got.task = ctx.Deadline()
					seen <- got
				})
				finish(w, r)
			}), platform.client(t))
			r := platformRequest(t.Context(), "/", "inv_1", 1)
			r.Header.Set(deadlineHeader, tt.value)

			w := serve(handler, r)

			got := receive(t, seen)
			if got.handler || got.task {
				t.Errorf("deadline reported in handler = %v, in task = %v; want neither", got.handler, got.task)
			}
			if w.Header().Get(requestEndHeader) != "1" {
				t.Error("an invalid deadline stopped the request from being tracked")
			}
			platform.next(t)
		})
	}
}

func TestRunsWorkWithoutAHandler(t *testing.T) {
	type result struct {
		deadline bool
		err      error
	}
	seen := make(chan result, 1)

	WaitUntil(context.Background(), func(ctx context.Context) {
		_, ok := Deadline(ctx)
		seen <- result{deadline: ok, err: ctx.Err()}
	})

	got := receive(t, seen)
	if got.deadline || got.err != nil {
		t.Fatalf("task context = deadline %v, error %v; want neither", got.deadline, got.err)
	}
}

func TestIgnoresANilTask(*testing.T) {
	WaitUntil(context.Background(), nil)
}

func TestKeepsRunningWorkWhenThePlatformDoesNotSupportIt(t *testing.T) {
	ran := make(chan struct{})
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(context.Context) { close(ran) })
		finish(w, r)
	}), nil)

	w := serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))

	receive(t, ran)
	if got := w.Header().Get(requestEndHeader); got != "" {
		t.Fatalf("%s = %q; want it unset", requestEndHeader, got)
	}
}

func TestStopsMarkingResponsesAfterAnEndCannotBeSent(t *testing.T) {
	silenceLogs(t)
	ours, theirs := net.Pipe()
	_ = theirs.Close()
	handler := newHandler(http.HandlerFunc(finish), newIPCClient(ours))

	first := serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
	second := serve(handler, platformRequest(t.Context(), "/", "inv_2", 2))

	if got := first.Header().Get(requestEndHeader); got != "1" {
		t.Fatalf("first response %s = %q; want 1", requestEndHeader, got)
	}
	if got := second.Header().Get(requestEndHeader); got != "" {
		t.Fatalf("second response %s = %q; want it unset after the end failed", requestEndHeader, got)
	}
}

func TestEndsEachConcurrentRequestOnce(t *testing.T) {
	const requests = 100
	platform := startFakePlatform(t)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("n")
		n, _ := strconv.Atoi(id)
		for range n % 4 {
			WaitUntil(r.Context(), func(ctx context.Context) {
				time.Sleep(time.Duration(n%3) * time.Millisecond)
				if n%2 == 0 {
					WaitUntil(ctx, func(context.Context) {})
				}
			})
		}
		finish(w, r)
	}), platform.client(t))

	var wg sync.WaitGroup
	for n := range requests {
		wg.Go(func() {
			path := "/?n=" + strconv.Itoa(n)
			w := serve(handler, platformRequest(t.Context(), path, "inv_"+strconv.Itoa(n), uint64(n))) //nolint:gosec // n is a small loop index
			if got := w.Header().Get(requestEndHeader); got != "1" {
				t.Errorf("request %d: %s = %q; want 1", n, requestEndHeader, got)
			}
		})
	}
	wg.Wait()

	ended := make(map[uint64]int)
	for range requests {
		got := platform.next(t)
		if got.invocationID() != "inv_"+strconv.FormatUint(got.requestID(), 10) {
			t.Fatalf("frame %+v mixes the ids of different requests", got)
		}
		ended[got.requestID()]++
	}
	serve(handler, platformRequest(t.Context(), "/?n=0", "inv_last", 1000))
	for {
		got := platform.next(t)
		if got.invocationID() == "inv_last" {
			break
		}
		ended[got.requestID()]++
	}
	for n := range uint64(requests) {
		if ended[n] != 1 {
			t.Errorf("request %d ended %d times; want once", n, ended[n])
		}
	}
}

func TestRunsWorkScheduledAfterTheRequestEndedWithoutEndingAgain(t *testing.T) {
	platform := startFakePlatform(t)
	captured := make(chan context.Context, 1)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured <- r.Context()
		finish(w, r)
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
	if got := platform.next(t); got.invocationID() != "inv_1" {
		t.Fatalf("frame = %+v", got)
	}

	ran := make(chan struct{})
	WaitUntil(receive(t, captured), func(context.Context) { close(ran) })
	receive(t, ran)
	serve(handler, platformRequest(t.Context(), "/", "inv_2", 2))

	if got := platform.next(t); got.invocationID() != "inv_2" {
		t.Fatalf("frame = %+v; want the next request's end, not a second end for inv_1", got)
	}
}

func TestConnectsOnlyWhenTheFirstRequestIsServed(t *testing.T) {
	platform := startFakePlatform(t)
	env := map[string]string{runtimeFeaturesEnv: "request-end", ipcPathEnv: platform.path}
	var dialed atomic.Bool
	dial := func(network, address string) (net.Conn, error) {
		dialed.Store(true)
		return dialIPC(network, address)
	}
	var client *ipcClient
	connect := sync.OnceValue(func() *ipcClient {
		client = connectIPC(func(key string) string { return env[key] }, dial)
		return client
	})

	handler := handlerWithIPC(http.HandlerFunc(finish), connect)
	if dialed.Load() {
		t.Fatal("connected before serving a request")
	}

	serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
	t.Cleanup(func() { _ = client.conn.Close() })
	if got := platform.next(t); got.invocationID() != "inv_1" {
		t.Fatalf("frame = %+v", got)
	}
}
