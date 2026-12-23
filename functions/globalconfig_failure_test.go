package functions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestGlobalConfigFailedWritePreservesResultAndDisablesLaterReads(t *testing.T) {
	ours, peer := net.Pipe()
	t.Cleanup(func() { _ = ours.Close(); _ = peer.Close() })
	client := newIPCClient(ours)
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldOutput) })
	readErr := errors.New("missing")
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		served, err := WithGlobalConfigRead(r.Context(), "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			_ = peer.Close()
			return GlobalConfigServed{Digest: "private-digest"}, readErr
		})
		if !served || !errors.Is(err, readErr) {
			t.Errorf("read = %v, %v", served, err)
		}
	}), client)
	serve(handler, configRequest(t.Context(), "private-invocation", 1))
	if client.usable() {
		t.Fatal("client remains usable after write failure")
	}
	later := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		served, err := WithGlobalConfigRead(r.Context(), "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			t.Error("called lookup after transport failure")
			return GlobalConfigServed{}, nil
		})
		if served || err != nil {
			t.Errorf("later read = %v, %v", served, err)
		}
	}), client)
	serve(later, configRequest(t.Context(), "inv_2", 2))
	if !strings.Contains(logs.String(), "IPC write failed") || strings.Contains(logs.String(), "private-") {
		t.Fatalf("unsafe or missing warning: %q", logs.String())
	}
}

type partialWriteConn struct {
	net.Conn

	writes int
}

func (c *partialWriteConn) Write(p []byte) (int, error) {
	c.writes++
	n, err := c.Conn.Write(p[:len(p)/2])
	if err != nil {
		return n, fmt.Errorf("partial write: %w", err)
	}
	return n, errors.New("ambiguous write")
}

func TestGlobalConfigPartialWriteIsNotRetried(t *testing.T) {
	silenceLogs(t)
	platform := startFakePlatform(t)
	client := platform.client(t)
	partial := &partialWriteConn{Conn: client.conn}
	client.conn = partial
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		served, err := WithGlobalConfigRead(r.Context(), "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
			return GlobalConfigServed{Digest: "digest"}, nil
		})
		if !served || err != nil {
			t.Errorf("read = %v, %v", served, err)
		}
	}), client)
	serve(handler, configRequest(t.Context(), "inv_1", 1))
	if partial.writes != 1 || client.usable() {
		t.Fatalf("writes = %d, usable = %v", partial.writes, client.usable())
	}
}

func TestGlobalConfigReadInWaitUntilPrecedesEnd(t *testing.T) {
	platform := startFakePlatform(t)
	started := make(chan struct{})
	release := make(chan struct{})
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		WaitUntil(r.Context(), func(ctx context.Context) {
			close(started)
			<-release
			served, err := WithGlobalConfigRead(ctx, "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
				return GlobalConfigServed{Digest: "digest"}, nil
			})
			if !served || err != nil {
				t.Errorf("read = %v, %v", served, err)
			}
		})
	}), platform.client(t))
	serve(handler, configRequest(t.Context(), "inv_work", 1))
	<-started
	close(release)
	if got := platform.next(t); got.Type != "metric" || got.invocationID() != "inv_work" {
		t.Fatalf("metric = %+v", got)
	}
	if got := platform.next(t); got.Type != "end" || got.invocationID() != "inv_work" {
		t.Fatalf("end = %+v", got)
	}
}

func TestGlobalConfigReadNeedsScopeNotJustHeaders(t *testing.T) {
	headers := make(http.Header)
	headers.Set("X-Vercel-Owner-Id", "team_123")
	headers.Set("X-Vercel-Edge-Config-Versions", "ecfg_123=1")
	ctx := WithHeaders(t.Context(), headers)
	served, err := WithGlobalConfigRead(ctx, "ecfg_123", func(GlobalConfigTarget) (GlobalConfigServed, error) {
		t.Error("called lookup without Handler")
		return GlobalConfigServed{}, nil
	})
	if served || err != nil {
		t.Fatalf("read = %v, %v", served, err)
	}
}
