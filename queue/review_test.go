package queue

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReceiveByIDRoutingFallback(t *testing.T) {
	clearQueueEnv(t)
	for _, tc := range []struct {
		name                   string
		first, second          Routing
		status, fallbackStatus int
		code                   string
		unpinned               bool
		wantErr                error
	}{
		{name: "follow to pin on 404", first: RoutingFollow, second: RoutingPin, status: 404},
		{name: "pin to follow on routing rejection", first: RoutingPin, second: RoutingFollow, status: 403, code: "routing_disabled"},
		{name: "explicitly unpinned", first: RoutingPin, status: 404, unpinned: true, wantErr: ErrMessageNotFound},
		{name: "transport-independent conflict", first: RoutingFollow, status: 409, wantErr: ErrMessageLocked},
		{name: "fallback message is locked", first: RoutingFollow, second: RoutingPin, status: 404, fallbackStatus: 409, wantErr: ErrMessageLocked},
		{name: "preserve original 404", first: RoutingFollow, second: RoutingPin, status: 404, fallbackStatus: 503, wantErr: ErrMessageNotFound},
		{name: "fallback authoritative after routing rejection", first: RoutingPin, second: RoutingFollow, status: 403, code: "routing_disabled", fallbackStatus: 503, wantErr: ErrServiceUnavailable},
		{name: "default routing with deployment ID", status: 404, wantErr: ErrMessageNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want(t, r.URL.Path, "/api/v3/topic/orders/consumer/billing/id/msg")
				if calls.Add(1) == 1 {
					if tc.first == RoutingDefault {
						want(t, r.Header.Get("Vqs-Deployment-Id"), "dpl_001")
						wantNoRouting(t, r.Header)
					} else {
						want(t, r.Header.Get("Vqs-Routing"), string(tc.first))
						want(t, r.Header.Get("Vqs-Routing-Source"), "explicit")
					}
					w.Header().Set("Vqs-Error-Code", tc.code)
					w.WriteHeader(tc.status)
					return
				}
				want(t, r.Header.Get("Vqs-Routing"), string(tc.second))
				want(t, r.Header.Get("Vqs-Routing-Source"), "explicit")
				if tc.fallbackStatus != 0 {
					w.WriteHeader(tc.fallbackStatus)
					return
				}
				writeDelivery(t, w, "msg", "receipt")
			}))
			defer broker.Close()
			opts := &ClientOptions{BaseURL: broker.URL, Routing: tc.first}
			if tc.unpinned {
				opts.DeploymentMode = DeploymentUnpinned
			} else {
				opts.DeploymentID = "dpl_001"
			}
			c, err := NewFromToken("fixture", opts)
			must(t, err)
			d, err := c.ReceiveByID(t.Context(), "orders", "billing", "msg", nil)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v; want %v", err, tc.wantErr)
				}
			} else {
				must(t, err)
				want(t, d.ID, "msg")
			}
			expected := int32(1)
			if tc.second != RoutingDefault {
				expected = 2
			}
			want(t, calls.Load(), expected)
		})
	}
}

func TestEmptyInlineDeliveryIsAcknowledged(t *testing.T) {
	for _, count := range []string{"", "0", "-2"} {
		t.Run("count="+count, func(t *testing.T) {
			var acked atomic.Bool
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Error("empty inline delivery was fetched instead of acknowledged")
					w.WriteHeader(http.StatusConflict)
					return
				}
				want(t, r.URL.Path, "/api/v3/topic/orders-created/consumer/billing/lease/lease-1")
				acked.Store(true)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer backend.Close()
			handled := false
			h := tokenClient(t, backend.URL).HTTPHandler(HandlerFunc(func(_ context.Context, m *Message) error {
				handled = true
				want(t, len(m.Body), 0)
				want(t, m.DeliveryCount, 1)
				return nil
			}), nil)
			r := binaryCallback(t, nil)
			r.Body = http.NoBody
			r.Header.Del("Ce-Vqsdeliverycount")
			if count != "" {
				r.Header.Set("Ce-Vqsdeliverycount", count)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			want(t, w.Code, http.StatusOK)
			want(t, handled, true)
			want(t, acked.Load(), true)
		})
	}
}

func TestReceiveDeliveryCountDefaults(t *testing.T) {
	for _, count := range []string{"", "0", "-2"} {
		t.Run("count="+count, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeDeliveryCount(t, w, "msg", "receipt", count)
			}))
			defer backend.Close()
			deliveries, err := tokenClient(t, backend.URL).Receive(t.Context(), "orders", "billing", nil)
			must(t, err)
			want(t, deliveries[0].DeliveryCount, 1)
		})
	}
}

func TestNestedAPIError(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusConflict, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"concurrency_coalesced_pending","message":"coalescing pending"},"originalMessageId":"original"}`))}
	defer closeBody(resp.Body)
	err := apiError(resp, true)
	var api *APIError
	if !errors.As(err, &api) {
		t.Fatalf("want APIError; got %v", err)
	}
	want(t, api.Code, "concurrency_coalesced_pending")
	want(t, api.Message, "coalescing pending")
	want(t, api.OriginalMessageID, "original")
	want(t, errors.Is(err, ErrMessageNotAvailable), true)
	want(t, alreadyHandled(err), false)
}

func TestRateLimitedLeaseCallsHonorRetryAfter(t *testing.T) {
	for _, mode := range []string{"renewal", "settlement"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			calls := make(chan time.Time, 2)
			action := func(context.Context) error {
				calls <- time.Now()
				return &APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 150 * time.Millisecond}
			}
			var done <-chan struct{}
			if mode == "renewal" {
				r := &renewal{stop: make(chan struct{}), done: make(chan struct{})}
				done = r.done
				go r.run(ctx, 0, time.Minute, action)
			} else {
				finished := make(chan struct{})
				done = finished
				go func() {
					defer close(finished)
					_ = retrySettlement(ctx, action)
				}()
			}
			var times []time.Time
			for len(times) < 2 {
				select {
				case ts := <-calls:
					times = append(times, ts)
				case <-done:
					t.Fatal("429 was not retried")
				case <-ctx.Done():
					t.Fatal("timed out waiting for retry")
				}
			}
			if pause := times[1].Sub(times[0]); pause < 150*time.Millisecond {
				t.Fatalf("retried after %s, before Retry-After elapsed", pause)
			}
			cancel()
			<-done
		})
	}
}

func TestFirstRenewalUsesServerLeaseDuration(t *testing.T) {
	now := time.Unix(0, 0)
	want(t, firstRenewalDelay(time.Minute, time.Time{}, now), time.Minute)
	want(t, firstRenewalDelay(time.Minute, now.Add(30*time.Second), now), 10*time.Second)
	want(t, firstRenewalDelay(time.Minute, now.Add(-time.Second), now), time.Duration(0))
}

func TestLocalBrokerSelectionAndRequestCredentialFallback(t *testing.T) {
	clearQueueEnv(t)
	requests := make(chan *http.Request, 3)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		w.WriteHeader(http.StatusAccepted)
	}))
	defer broker.Close()
	t.Setenv(queueURLEnv, strings.Replace(broker.URL, "http:", "HTTP:", 1)+"///")
	t.Setenv(queueTokenEnv, "local-fixture")
	t.Setenv(oidcTokenEnv, "oidc-fixture")
	local, err := New(&ClientOptions{DeploymentID: "dpl_001"})
	must(t, err)
	_, err = local.SendBytes(t.Context(), "orders", nil, nil)
	must(t, err)
	r := <-requests
	want(t, r.URL.Path, "/api/v3/topic/orders")
	want(t, r.Header.Get("Authorization"), "Bearer local-fixture")
	want(t, r.Header.Get("Vqs-Routing"), "")
	want(t, r.Header.Get("User-Agent"), "vercel-go/queue")
	// An explicit override does not use local credentials or broker protocol,
	// even if its URL equals the local configuration.
	t.Setenv(queueURLEnv, broker.URL)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	override, err := NewFromRequest(req, &ClientOptions{BaseURL: broker.URL, DeploymentID: "dpl_001"})
	must(t, err)
	_, err = override.SendBytes(t.Context(), "orders", nil, nil)
	must(t, err)
	r = <-requests
	want(t, r.Header.Get("Authorization"), "Bearer oidc-fixture")
	wantNoRouting(t, r.Header)
	want(t, r.Header.Get("Vqs-Deployment-Id"), "dpl_001")
}

func TestPollRejectsTopicsWithoutMuxRoutes(t *testing.T) {
	mux := NewServeMux()
	mux.HandleFunc("orders-*", func(context.Context, *Message) error { return nil })
	_, err := pollOptions(mux, &PollOptions{ConsumerGroup: "billing", Topics: []string{"orders-created", "shipping"}})
	requireField(t, err, "PollOptions.Topics")
	_, err = pollOptions(mux, &PollOptions{ConsumerGroup: "billing", Topics: []string{"orders-created"}})
	must(t, err)
}

func TestPollSettlesAfterHandlerReturnsOnShutdown(t *testing.T) {
	started := make(chan struct{})
	acked := make(chan struct{}, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writeDelivery(t, w, "msg", "receipt")
		case http.MethodDelete:
			acked <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected lease operation", r.Method)
		}
	}))
	defer backend.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	c := tokenClient(t, backend.URL)
	go func() {
		finished <- c.Poll(ctx, HandlerFunc(func(ctx context.Context, _ *Message) error {
			close(started)
			<-ctx.Done()
			return nil
		}), &PollOptions{Topics: []string{"orders"}, ConsumerGroup: "billing"})
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("handler did not start")
	}
	select {
	case err := <-finished:
		must(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Poll did not drain")
	}
	select {
	case <-acked:
	default:
		t.Fatal("message was not ACKed on shutdown")
	}
}

func requireField(t *testing.T, err error, field string) {
	t.Helper()
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("want ValidationError; got %v", err)
	}
	want(t, validation.Field, field)
}

func TestBatchAndTopicValidation(t *testing.T) {
	c := tokenClient(t, "http://example.invalid")
	_, err := c.SendBatch(t.Context(), "orders", []BatchMessage{{}}, nil)
	requireField(t, err, "BatchMessage.Payload")
	_, err = c.SendBatch(t.Context(), "orders", []BatchMessage{{Body: []byte{}, Options: &SendOptions{Headers: http.Header{"X-Test": {"bad\nvalue"}}}}}, nil)
	requireField(t, err, "SendOptions.Headers")
	_, err = c.SendBytes(t.Context(), "orders.created", nil, nil)
	requireField(t, err, "topic")
}

func TestReadDeliveryBodyLimit(t *testing.T) {
	got, err := readDeliveryBody(strings.NewReader("abcd"), 4)
	must(t, err)
	want(t, string(got), "abcd")
	reader := strings.NewReader("1234567890")
	_, err = readDeliveryBody(reader, 4)
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("want ErrPayloadTooLarge; got %v", err)
	}
	want(t, reader.Len(), 5)
}
