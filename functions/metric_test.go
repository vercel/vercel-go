package functions

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
)

func TestMetricWritesRequestAttributedFrameBeforeEnd(t *testing.T) {
	platform := startFakePlatform(t)
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Metric(r.Context(), "query.duration_ms", 12.5, map[string]string{"plan": "pro"})
		finish(w, r)
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/", "inv_1", 42))

	want := `{"type":"custom-metric","payload":{"context":{"invocationId":"inv_1","requestId":42},"metric":{"name":"query.duration_ms","value":12.5,"attributes":{"plan":"pro"}}}}` + "\x00"
	if got := string(platform.nextRaw(t)); got != want {
		t.Fatalf("metric frame = %q; want %q", got, want)
	}
	if got := platform.next(t); got.Type != "end" || got.requestID() != 42 {
		t.Fatalf("end frame = %+v", got)
	}
}

func TestMetricFromWaitUntil(t *testing.T) {
	platform := startFakePlatform(t)
	ready := make(chan struct{})
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(ctx context.Context) {
			<-ready
			Metric(ctx, "jobs.finished", 1, nil)
		})
		finish(w, r)
	}), platform.client(t))

	serve(handler, platformRequest(t.Context(), "/", "inv_1", 7))
	close(ready)

	want := `{"type":"custom-metric","payload":{"context":{"invocationId":"inv_1","requestId":7},"metric":{"name":"jobs.finished","value":1}}}` + "\x00"
	if got := string(platform.nextRaw(t)); got != want {
		t.Fatalf("metric frame = %q; want %q", got, want)
	}
	if got := platform.next(t); got.Type != "end" || got.requestID() != 7 {
		t.Fatalf("end frame = %+v", got)
	}
}

func TestMetricIgnoresInvalidAndInactiveInvocations(t *testing.T) {
	platform := startFakePlatform(t)
	var ended context.Context
	handler := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ended = r.Context() //nolint:fatcontext // deliberately retain the context to test calls after End
		Metric(ended, "", 1, nil)
		Metric(ended, "vercel.internal", 1, nil)
		Metric(ended, strings.Repeat("a", 64), 1, nil)
		Metric(ended, "not.finite", math.Inf(1), nil)
		Metric(ended, "invalid.attribute", 1, map[string]string{"empty": ""})
		finish(w, r)
	}), platform.client(t))

	Metric(t.Context(), "not.on.vercel", 1, nil)
	serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
	Metric(ended, "too.late", 1, nil)
	serve(handler, platformRequest(t.Context(), "/", "inv_2", 2))

	for _, id := range []uint64{1, 2} {
		if got := platform.next(t); got.Type != "end" || got.requestID() != id {
			t.Fatalf("expected end frame for request %d, got %+v", id, got)
		}
	}
}
