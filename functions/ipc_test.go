package functions

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const frameTimeout = 5 * time.Second

type frame struct {
	Type    string `json:"type"`
	Payload struct {
		Context struct {
			InvocationID string `json:"invocationId"`
			RequestID    uint64 `json:"requestId"`
		} `json:"context"`
	} `json:"payload"`
}

func (f frame) invocationID() string { return f.Payload.Context.InvocationID }

func (f frame) requestID() uint64 { return f.Payload.Context.RequestID }

// fakePlatform listens on a unix socket like Vercel's IPC socket and collects the
// NUL-delimited frames that a client writes
type fakePlatform struct {
	path     string
	raw      chan []byte
	accepted chan struct{}
}

func startFakePlatform(t *testing.T) *fakePlatform {
	t.Helper()

	// t.TempDir paths can exceed the length limit of unix socket paths on macOS
	dir, err := os.MkdirTemp("", "vgo") //nolint:usetesting // see above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	path := filepath.Join(dir, "ipc.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	platform := &fakePlatform{path: path, raw: make(chan []byte, 1024), accepted: make(chan struct{})}
	go platform.serve(listener)

	return platform
}

func (p *fakePlatform) serve(listener net.Listener) {
	conn, err := listener.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	close(p.accepted)

	reader := bufio.NewReader(conn)
	for {
		message, err := reader.ReadBytes(0)
		if err != nil {
			return
		}
		p.raw <- message
	}
}

// client connects an ipcClient to the platform
func (p *fakePlatform) client(t *testing.T) *ipcClient {
	t.Helper()

	conn, err := dialIPC("unix", p.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return newIPCClient(conn)
}

func (p *fakePlatform) nextRaw(t *testing.T) []byte {
	t.Helper()

	select {
	case message := <-p.raw:
		return message
	case <-time.After(frameTimeout):
		t.Fatal("timed out waiting for a message on the IPC socket")
		return nil
	}
}

func (p *fakePlatform) next(t *testing.T) frame {
	t.Helper()

	message := p.nextRaw(t)
	var got frame
	err := json.Unmarshal(message[:len(message)-1], &got)
	if err != nil {
		t.Fatalf("message %q is not JSON followed by a NUL byte: %v", message, err)
	}

	return got
}

func silenceLogs(t *testing.T) {
	t.Helper()

	previous := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(previous) })
}

func TestEndMessageIsOneNulTerminatedJSONObject(t *testing.T) {
	platform := startFakePlatform(t)
	client := platform.client(t)

	client.sendEnd("inv_1", 42)

	want := `{"type":"end","payload":{"context":{"invocationId":"inv_1","requestId":42}}}` + "\x00"
	if got := string(platform.nextRaw(t)); got != want {
		t.Fatalf("message = %q; want %q", got, want)
	}
}

func TestEndMessageEscapesNulInInvocationID(t *testing.T) {
	platform := startFakePlatform(t)
	client := platform.client(t)

	client.sendEnd("a\x00b", 1)
	client.sendEnd("next", 2)

	if got := platform.next(t); got.invocationID() != "a\x00b" || got.requestID() != 1 {
		t.Fatalf("first frame = %+v", got)
	}
	if got := platform.next(t); got.invocationID() != "next" || got.requestID() != 2 {
		t.Fatalf("second frame = %+v", got)
	}
}

func TestConnectsWhenPlatformAdvertisesSupport(t *testing.T) {
	platform := startFakePlatform(t)
	env := map[string]string{runtimeFeaturesEnv: "request-end", ipcPathEnv: platform.path}

	client := connectIPC(func(key string) string { return env[key] }, dialIPC)
	if client == nil {
		t.Fatal("connectIPC returned nil")
	}
	t.Cleanup(func() { _ = client.conn.Close() })

	client.sendEnd("inv_1", 7)
	if got := platform.next(t); got.invocationID() != "inv_1" || got.requestID() != 7 {
		t.Fatalf("frame = %+v", got)
	}
}

func TestConnectsWhenRequestEndIsOneOfSeveralFeatures(t *testing.T) {
	platform := startFakePlatform(t)
	env := map[string]string{runtimeFeaturesEnv: "other,request-end", ipcPathEnv: platform.path}

	client := connectIPC(func(key string) string { return env[key] }, dialIPC)
	if client == nil {
		t.Fatal("connectIPC returned nil")
	}
	t.Cleanup(func() { _ = client.conn.Close() })

	client.sendEnd("inv_1", 7)
	if got := platform.next(t); got.invocationID() != "inv_1" || got.requestID() != 7 {
		t.Fatalf("frame = %+v", got)
	}
}

func TestDoesNotConnectWithoutPlatformSupport(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{name: "features missing", env: map[string]string{ipcPathEnv: "/tmp/ipc.sock"}},
		{name: "feature not listed", env: map[string]string{runtimeFeaturesEnv: "other", ipcPathEnv: "/tmp/ipc.sock"}},
		{name: "feature name has surrounding spaces", env: map[string]string{runtimeFeaturesEnv: "request-end ", ipcPathEnv: "/tmp/ipc.sock"}},
		{name: "feature name only partly matches", env: map[string]string{runtimeFeaturesEnv: "request-end-v2", ipcPathEnv: "/tmp/ipc.sock"}},
		{name: "socket path missing", env: map[string]string{runtimeFeaturesEnv: "request-end"}},
		{name: "socket path empty", env: map[string]string{runtimeFeaturesEnv: "request-end", ipcPathEnv: ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dial := func(string, string) (net.Conn, error) {
				t.Error("dialed the socket")
				return nil, errors.New("unexpected dial")
			}

			if client := connectIPC(func(key string) string { return tt.env[key] }, dial); client != nil {
				t.Fatalf("connectIPC = %+v; want nil", client)
			}
		})
	}
}

func TestDoesNotMarkResponsesWhenTheSocketCannotBeDialed(t *testing.T) {
	silenceLogs(t)
	env := map[string]string{runtimeFeaturesEnv: "request-end", ipcPathEnv: "/nonexistent/ipc.sock"}
	handler := newHandler(http.HandlerFunc(finish), connectIPC(func(key string) string { return env[key] }, dialIPC))

	w := serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))

	if got := w.Header().Get(requestEndHeader); got != "" {
		t.Fatalf("%s = %q; want it unset", requestEndHeader, got)
	}
}

func TestStopsMarkingResponsesAfterAnEndTimesOut(t *testing.T) {
	silenceLogs(t)
	// net.Pipe writes block until the other side reads, which stands in for a full socket buffer
	ours, theirs := net.Pipe()
	t.Cleanup(func() { _ = theirs.Close() })
	client := newIPCClient(ours)
	client.writeTimeout = 50 * time.Millisecond
	handler := newHandler(http.HandlerFunc(finish), client)

	done := make(chan *httptest.ResponseRecorder)
	go func() {
		done <- serve(handler, platformRequest(t.Context(), "/", "inv_1", 1))
	}()
	first := receive(t, done)
	second := serve(handler, platformRequest(t.Context(), "/", "inv_2", 2))

	if got := first.Header().Get(requestEndHeader); got != "1" {
		t.Fatalf("first response %s = %q; want 1", requestEndHeader, got)
	}
	if got := second.Header().Get(requestEndHeader); got != "" {
		t.Fatalf("second response %s = %q; want it unset after the end timed out", requestEndHeader, got)
	}
}
