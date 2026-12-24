package queue

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestServeMux(t *testing.T) {
	mux := NewServeMux()
	var calls []string
	middleware := func(name string) Middleware {
		return func(next Handler) Handler {
			return HandlerFunc(func(ctx context.Context, m *Message) error {
				calls = append(calls, name+" start")
				err := next.HandleMessage(ctx, m)
				calls = append(calls, name+" end")
				if err != nil {
					return fmt.Errorf("wrapped topic handler: %w", err)
				}
				return nil
			})
		}
	}
	mux.Use(middleware("one"), middleware("two"))
	for _, pattern := range []string{"*", "orders-*", "orders-europe-*", "orders-europe-created"} {
		mux.HandleFunc(pattern, func(context.Context, *Message) error { calls = append(calls, pattern); return nil })
	}
	for _, test := range []struct{ topic, pattern string }{
		{"orders-europe-created", "orders-europe-created"}, {"orders-europe-updated", "orders-europe-*"},
		{"orders-updated", "orders-*"}, {"shipping", "*"},
	} {
		calls = nil
		must(t, mux.HandleMessage(t.Context(), &Message{Topic: test.topic}))
		expected := []string{"one start", "two start", test.pattern, "two end", "one end"}
		if !reflect.DeepEqual(calls, expected) {
			t.Errorf("topic %q: got %v; want %v", test.topic, calls, expected)
		}
	}
}

func TestPollValidation(t *testing.T) {
	clearQueueEnv(t)
	mux := NewServeMux()
	mux.HandleFunc("orders-*", func(context.Context, *Message) error { return nil })
	client := tokenClient(t, "http://localhost")
	cases := []struct {
		options *PollOptions
		field   string
	}{
		{nil, "PollOptions.ConsumerGroup"},
		{&PollOptions{ConsumerGroup: "billing"}, "PollOptions.Topics"},
		{&PollOptions{ConsumerGroup: "billing", Topics: []string{"orders-*"}}, "PollOptions.Topics"},
	}
	for _, test := range cases {
		var validation *ValidationError
		err := client.Poll(t.Context(), mux, test.options)
		if !errors.As(err, &validation) {
			t.Fatalf("want ValidationError, got %v", err)
		}
		want(t, validation.Field, test.field)
	}
	noRegion, err := New(nil)
	must(t, err)
	err = noRegion.Poll(t.Context(), mux, &PollOptions{ConsumerGroup: "billing", Topics: []string{"orders"}})
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	want(t, validation.Field, "ClientOptions.Region")
}

func TestPollConcreteTopics(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		polled := make(chan string, 16)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case polled <- r.URL.Path:
			default:
			}
			want(t, r.Header.Get("Vqs-Cursor-Fallback"), "earliest")
			want(t, r.Header.Get("Vqs-Max-Messages"), "2")
			w.WriteHeader(http.StatusNoContent)
		}))
		mux := NewServeMux()
		handler := func(context.Context, *Message) error { return errors.New("unexpected handler invocation") }
		opts := &PollOptions{ConsumerGroup: "billing", Concurrency: 2, BatchSize: 10, CursorFallback: CursorEarliest, PollInterval: time.Millisecond}
		if explicit {
			mux.HandleFunc("orders-*", handler)
			opts.Topics = []string{"orders-created", "orders-updated"}
		} else {
			mux.HandleFunc("orders-created", handler)
			mux.HandleFunc("orders-updated", handler)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		done := make(chan error, 1)
		client := tokenClient(t, server.URL)
		go func() { done <- client.Poll(ctx, mux, opts) }()
		for _, topic := range []string{"orders-created", "orders-updated"} {
			select {
			case path := <-polled:
				want(t, path, "/api/v3/topic/"+topic+"/consumer/billing")
			case <-ctx.Done():
				t.Error("Poll did not reach topic", topic)
			}
		}
		cancel()
		err := <-done
		server.Close()
		must(t, err)
	}
}
