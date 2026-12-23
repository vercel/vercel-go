package functions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func configRequest(ctx context.Context, invocation string, id uint64) *http.Request {
	r := platformRequest(ctx, "/", invocation, id)
	r.Header.Set("X-Vercel-Owner-Id", "team_123")
	r.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_123=12345")
	return r
}

func TestHandlerGlobalConfigOverlappingInvocations(t *testing.T) {
	platform := startFakePlatform(t)
	client := platform.client(t)
	previous := processIPC
	processIPC = sync.OnceValue(func() *ipcClient { return client })
	t.Cleanup(func() { processIPC = previous })

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan struct{})
	handler := Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		served, err := WithGlobalConfigRead(r.Context(), "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			if r.URL.Path == "/first" {
				close(firstStarted)
				<-releaseFirst
			}
			return GlobalConfigServed{Digest: "digest"}, nil
		})
		if !served || err != nil {
			t.Errorf("served = %v, err = %v", served, err)
		}
	}))
	first := configRequest(t.Context(), "inv_first", 1)
	first.URL.Path = "/first"
	go func() {
		serve(handler, first)
		close(firstDone)
	}()
	<-firstStarted
	serve(handler, configRequest(t.Context(), "inv_second", 2))
	close(releaseFirst)
	<-firstDone
	readIDs := make(map[string]bool)
	for _, want := range []struct {
		typeName   string
		invocation string
		requestID  uint64
	}{
		{"metric", "inv_second", 2},
		{"end", "inv_second", 2},
		{"metric", "inv_first", 1},
		{"end", "inv_first", 1},
	} {
		raw := platform.nextRaw(t)
		var got struct {
			Type    string `json:"type"`
			Payload struct {
				Context endContext `json:"context"`
				Payload struct {
					ReadID string `json:"edgeConfigRequestId"`
				} `json:"payload"`
			} `json:"payload"`
		}
		decodeErr := json.Unmarshal(raw[:len(raw)-1], &got)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if got.Type != want.typeName || got.Payload.Context.InvocationID != want.invocation || got.Payload.Context.RequestID != want.requestID {
			t.Fatalf("frame = %s, want %+v", raw, want)
		}
		if got.Type == "metric" {
			id := got.Payload.Payload.ReadID
			if !strings.HasPrefix(id, "ecfg:req:") || readIDs[id] {
				t.Fatalf("invalid or repeated read ID %q", id)
			}
			readIDs[id] = true
		}
	}
}

func TestGlobalConfigReadDeclinesWithoutSupportedContext(t *testing.T) {
	for _, tt := range []struct {
		name     string
		owner    string
		versions string
		id       string
	}{
		{"missing owner", "", "ecfg_123=1", "ecfg_123"},
		{"invalid owner", "team/secret", "ecfg_123=1", "ecfg_123"},
		{"missing version", "team_1", "", "ecfg_123"},
		{"wrong id", "team_1", "ecfg_456=1", "ecfg_123"},
		{"invalid id", "team_1", "ecfg_../secret=1", "ecfg_../secret"},
		{"zero version", "team_1", "ecfg_123=0", "ecfg_123"},
		{"negative version", "team_1", "ecfg_123=-1", "ecfg_123"},
		{"invalid timestamp", "team_1", "ecfg_123=oops", "ecfg_123"},
		{"duplicate id", "team_1", "ecfg_123=1;ecfg_123=2", "ecfg_123"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			platform := startFakePlatform(t)
			handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				served, err := WithGlobalConfigRead(r.Context(), tt.id, func(GlobalConfigTarget) (GlobalConfigServed, error) {
					t.Error("lookup called without supported metadata")
					return GlobalConfigServed{}, nil
				})
				if served || err != nil {
					t.Errorf("served = %v, err = %v", served, err)
				}
			}), platform.client(t))
			r := platformRequest(t.Context(), "/", "inv_1", 1)
			r.Header.Set("X-Vercel-Owner-Id", tt.owner)
			r.Header.Set("X-Vercel-Edge-Config-Versions", tt.versions)
			serve(handler, r)
			if got := platform.next(t); got.Type != "end" {
				t.Fatalf("unexpected frame: %+v", got)
			}
		})
	}
}

func TestGlobalConfigReadDeclineCancellationAndEndedScope(t *testing.T) {
	platform := startFakePlatform(t)
	var saved context.Context
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		saved = r.Context() //nolint:fatcontext // test the request context after its scope has ended
		served, err := WithGlobalConfigRead(saved, "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			return GlobalConfigServed{}, nil
		})
		if served || err != nil {
			t.Errorf("decline = %v, %v", served, err)
		}
		ctx, cancel := context.WithCancel(saved)
		cancel()
		served, err = WithGlobalConfigRead(ctx, "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			t.Error("canceled lookup called")
			return GlobalConfigServed{}, nil
		})
		if served || !errors.Is(err, context.Canceled) {
			t.Errorf("canceled = %v, %v", served, err)
		}
	}), platform.client(t))
	serve(handler, configRequest(t.Context(), "inv_1", 1))
	if got := platform.next(t); got.Type != "end" {
		t.Fatalf("unexpected frame: %+v", got)
	}
	served, err := WithGlobalConfigRead(saved, "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
		t.Error("ended lookup called")
		return GlobalConfigServed{}, nil
	})
	if served || err != nil {
		t.Fatalf("ended = %v, %v", served, err)
	}
}
