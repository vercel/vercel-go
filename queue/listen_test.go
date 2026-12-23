package queue

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func binaryCallback(t *testing.T, body io.Reader) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", body)
	r.Header.Set("Ce-Type", binaryEvent)
	r.Header.Set("Ce-Vqsqueuename", "orders.created")
	r.Header.Set("Ce-Vqsconsumergroup", "billing")
	r.Header.Set("Ce-Vqsmessageid", "msg-1")
	r.Header.Set("Ce-Vqsregion", "lhr1")
	r.Header.Set("Ce-Vqsreceipthandle", "lease-1")
	r.Header.Set("Ce-Vqsdeliverycount", "4")
	r.Header.Set("Ce-Vqscreatedat", fixtureTimestamp)
	r.Header.Set("Ce-Vqsexpiresat", fixtureExpires)
	r.Header.Set("Ce-Vqsvisibilitydeadline", time.Now().Add(3*time.Minute).UTC().Format(time.RFC3339Nano))
	r.Header.Set("Content-Type", jsonContent)
	r.Header.Set(oidcHeader, "callback-token")
	return r
}

func TestBinaryCallbackAndContextCredentials(t *testing.T) {
	clearQueueEnv(t)
	t.Setenv(oidcTokenEnv, "ambient-token")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want(t, r.Header.Get("Authorization"), "Bearer callback-token")
		calls.Add(1)
		switch r.Method {
		case http.MethodPost:
			want(t, r.URL.Path, "/iad1/api/v3/topic/orders.processed")
			want(t, requestBody(t, r), `{"id":"msg-1"}`)
			writeTestBody(t, w, `{"messageId":"next"}`)
		case http.MethodDelete:
			want(t, r.URL.Path, "/lhr1/api/v3/topic/orders.created/consumer/billing/lease/lease-1")
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected request", r.Method)
		}
	}))
	defer server.Close()
	c, err := New(&ClientOptions{ResolveBaseURL: func(region string) string { return server.URL + "/" + region }})
	must(t, err)
	handled := false
	h := c.HTTPHandler(HandlerFunc(func(ctx context.Context, m *Message) error {
		handled = true
		want(t, m.ID, "msg-1")
		want(t, m.Topic, "orders.created")
		want(t, m.ConsumerGroup, "billing")
		want(t, m.Region, "lhr1")
		want(t, m.DeliveryCount, 4)
		want(t, m.CreatedAt.Format(time.RFC3339), fixtureTimestamp)
		want(t, m.ExpiresAt.Format(time.RFC3339), fixtureExpires)
		want(t, m.VisibilityDeadline.IsZero(), false)
		want(t, string(m.Body), `{"orderId":"one"}`)
		result, err := c.SendJSON(ctx, "orders.processed", map[string]string{"id": m.ID}, nil)
		want(t, result.MessageID, "next")
		return err
	}), nil)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, binaryCallback(t, strings.NewReader(`{"orderId":"one"}`)))
	want(t, recorder.Code, http.StatusOK)
	want(t, handled, true)
	want(t, calls.Load(), int32(2))
}

func TestCallbackFetch(t *testing.T) {
	clearQueueEnv(t)
	for _, mode := range []string{"v1-structured", "v2-no-receipt", "v2-no-body"} {
		t.Run(mode, func(t *testing.T) {
			var fetched, acked atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					fetched.Store(true)
					want(t, r.URL.Path, "/api/v3/topic/orders.created/consumer/billing/id/msg-1")
					want(t, r.Header.Get("Accept"), multipartMixed)
					want(t, r.Header.Get("Vqs-Visibility-Timeout-Seconds"), "300")
					writeDelivery(t, w, "msg-1", "fetched-receipt")
				case http.MethodDelete:
					acked.Store(true)
					want(t, r.URL.Path, "/api/v3/topic/orders.created/consumer/billing/lease/fetched-receipt")
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("unexpected request", r.Method)
				}
			}))
			defer server.Close()
			handler := tokenClient(t, server.URL).HTTPHandler(HandlerFunc(func(_ context.Context, m *Message) error {
				want(t, string(m.Body), `{"id":"msg-1"}`)
				want(t, m.DeliveryCount, 2)
				return nil
			}), nil)
			var r *http.Request
			switch mode {
			case "v1-structured":
				r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/trigger", strings.NewReader(`{"type":"com.vercel.queue.v1beta","source":"urn:vercel:queues","id":"event-1","specversion":"1.0","data":{"queueName":"orders.created","consumerGroup":"billing","messageId":"msg-1"}}`))
				r.Header.Set("Content-Type", structuredContent+"; charset=utf-8")
			case "v2-no-receipt":
				r = binaryCallback(t, strings.NewReader("ignored"))
				r.Header.Del("Ce-Vqsreceipthandle")
			case "v2-no-body":
				r = binaryCallback(t, nil)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, r)
			want(t, recorder.Code, http.StatusOK)
			want(t, fetched.Load(), true)
			want(t, acked.Load(), true)
		})
	}
}

func TestCallbackSkips(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusGone} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		client := tokenClient(t, server.URL)
		h := client.HTTPHandler(HandlerFunc(func(context.Context, *Message) error {
			t.Error("already-processed message reached handler")
			return nil
		}), nil)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, binaryCallback(t, nil))
		want(t, recorder.Code, http.StatusOK)
		server.Close()
	}
}

func TestCallbackRejectsInvalid(t *testing.T) {
	c, err := New(nil)
	must(t, err)
	h := c.HTTPHandler(HandlerFunc(func(context.Context, *Message) error { t.Error("invalid callback reached handler"); return nil }), nil)
	for _, r := range []*http.Request{
		httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"type":"unsupported"}`)),
		binaryCallback(t, strings.NewReader("payload")),
	} {
		r.Header.Set("Ce-Vqsregion", "not.a.vercel.region")
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, r)
		want(t, recorder.Code, http.StatusBadRequest)
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	want(t, recorder.Code, http.StatusMethodNotAllowed)
	want(t, recorder.Header().Get("Allow"), http.MethodPost)
}

func TestCallbackRetryAfter(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want(t, r.Method, http.MethodPatch)
		want(t, requestBody(t, r), `{"visibilityTimeoutSeconds":11}`)
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := tokenClient(t, server.URL)
	cause := errors.New("rate limited downstream")
	directive := RetryAfter(10500*time.Millisecond, cause)
	if !errors.Is(directive, cause) {
		t.Fatal("RetryAfter did not wrap the error")
	}
	recorder := httptest.NewRecorder()
	client.HTTPHandler(HandlerFunc(func(context.Context, *Message) error { return directive }), nil).ServeHTTP(recorder, binaryCallback(t, strings.NewReader(`{}`)))
	want(t, recorder.Code, http.StatusOK)
	want(t, attempts.Load(), int32(3))
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLeaseSettlementOrdering(t *testing.T) {
	for _, mode := range []string{"ack", "retry"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			handlerReturned := make(chan struct{})
			release := make(chan struct{})
			canceled := make(chan struct{})
			operations := make(chan string, 4)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			transport := testTransport(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPatch && requestBody(t, r) == `{"visibilityTimeoutSeconds":300}`:
					close(started)
					select {
					case <-r.Context().Done():
						close(canceled)
					case <-release:
					}
					operations <- "renewal complete"
				case r.Method == http.MethodDelete:
					select {
					case <-canceled:
					case <-ctx.Done():
						t.Error("renewal was not canceled before ACK")
					}
					operations <- "ack"
				default:
					operations <- "retry"
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: make(http.Header)}, nil
			})
			c, err := NewFromToken("test", &ClientOptions{HTTPClient: &http.Client{Transport: transport}})
			must(t, err)
			d := newDelivery(c, Message{Topic: "orders", ConsumerGroup: "billing", VisibilityDeadline: time.Now().Add(-time.Second)}, "receipt")
			finished := make(chan error, 1)
			go func() {
				finished <- processDelivery(ctx, d, HandlerFunc(func(ctx context.Context, _ *Message) error {
					select {
					case <-started:
					case <-ctx.Done():
						return errors.New("renewal did not start")
					}
					close(handlerReturned)
					if mode == "retry" {
						return RetryAfter(time.Second, nil)
					}
					return nil
				}), defaultVisibility)
			}()
			select {
			case <-handlerReturned:
			case <-ctx.Done():
				t.Fatal("handler did not return")
			}
			if mode == "retry" {
				select {
				case operation := <-operations:
					t.Fatal("operation before renewal settled:", operation)
				case <-time.After(20 * time.Millisecond):
				}
				close(release)
			}
			select {
			case err := <-finished:
				must(t, err)
			case <-ctx.Done():
				t.Fatal("settlement did not finish")
			}
			if mode == "retry" {
				want(t, <-operations, "renewal complete")
				want(t, <-operations, "retry")
			} else {
				select {
				case <-canceled:
				default:
					t.Fatal("renewal was not canceled")
				}
			}
		})
	}
}

func TestSubscriberDrains(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want(t, r.Method, http.MethodDelete)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	handler := tokenClient(t, backend.URL).HTTPHandler(HandlerFunc(func(ctx context.Context, _ *Message) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return errors.New("handler context canceled before draining")
		}
	}), nil)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	var listen net.ListenConfig
	listener, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)
	stopped := make(chan error, 1)
	go func() { stopped <- serveSubscriber(ctx, server, listener, time.Second) }()
	request := binaryCallback(t, strings.NewReader(`{}`))
	request.URL = &url.URL{Scheme: "http", Host: listener.Addr().String(), Path: "/"}
	request.RequestURI = ""
	// httptest.NewRequest sets server-side fields. The client request body and
	// protocol headers are unchanged when we turn it into an outbound request.
	sent := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Do(request)
		if err == nil {
			defer func() { _ = resp.Body.Close() }()
			want(t, resp.StatusCode, http.StatusOK)
		}
		sent <- err
	}()
	select {
	case <-started:
	case err := <-sent:
		t.Fatalf("callback never started: %v", err)
	case <-time.After(time.Second):
		t.Fatal("callback never started")
	}
	cancel()
	select {
	case err := <-stopped:
		t.Errorf("server stopped before handler finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-sent:
		must(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("callback did not finish")
	}
	select {
	case err := <-stopped:
		must(t, err)
	case <-time.After(time.Second):
		t.Fatal("server did not drain")
	}
}
