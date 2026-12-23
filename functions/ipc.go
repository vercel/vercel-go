package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// runtimeFeaturesEnv lists, separated by commas, the optional features the
	// platform supports for this function.
	runtimeFeaturesEnv = "VERCEL_RUNTIME_FEATURES"
	requestEndFeature  = "request-end"
	ipcPathEnv         = "VERCEL_IPC_PATH"

	ipcDialTimeout = 5 * time.Second
	// An end message is about 100 bytes, so a write that takes longer than this
	// means the platform stopped reading. The handler goroutine waits for it.
	ipcWriteTimeout = time.Second
)

// processIPC connects to the platform once per process, because the platform
// accepts a single connection from each child process and the SDK never
// reconnects.
var processIPC = sync.OnceValue(func() *ipcClient {
	return connectIPC(os.Getenv, dialIPC)
})

type ipcDialer func(network, address string) (net.Conn, error)

func dialIPC(network, address string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: ipcDialTimeout}
	return dialer.DialContext(context.Background(), network, address) //nolint:wrapcheck // the error already names the operation and address
}

// ipcClient writes NUL-delimited JSON messages to the platform's IPC socket.
// It only writes, and it stops being usable after its first failed write.
type ipcClient struct {
	mu           sync.Mutex
	conn         net.Conn
	writeTimeout time.Duration
	broken       atomic.Bool
}

// connectIPC returns nil unless the platform advertises support for ending
// requests and gives the socket's path. A failed dial is logged and returns nil.
func connectIPC(getenv func(string) string, dial ipcDialer) *ipcClient {
	if !slices.Contains(strings.Split(getenv(runtimeFeaturesEnv), ","), requestEndFeature) {
		return nil
	}
	path := getenv(ipcPathEnv)
	if path == "" {
		return nil
	}

	conn, err := dial("unix", path)
	if err != nil {
		log.Printf("functions: connect to the Vercel IPC socket, WaitUntil will not keep invocations active: %v", err)
		return nil
	}

	return newIPCClient(conn)
}

func newIPCClient(conn net.Conn) *ipcClient {
	return &ipcClient{conn: conn, writeTimeout: ipcWriteTimeout}
}

// usable reports whether a request can rely on the client to send its end
// message. It is safe to call on a nil client.
func (c *ipcClient) usable() bool {
	return c != nil && !c.broken.Load()
}

type endMessage struct {
	Type    string     `json:"type"`
	Payload endPayload `json:"payload"`
}

type endPayload struct {
	Context endContext `json:"context"`
}

type endContext struct {
	InvocationID string `json:"invocationId"`
	RequestID    uint64 `json:"requestId"`
}

// encodeEnd returns the end message for a request, terminated by the NUL byte
// that delimits messages. JSON escapes any NUL inside a string, so the
// terminator is unambiguous.
func encodeEnd(invocationID string, requestID uint64) ([]byte, error) {
	message, err := json.Marshal(endMessage{
		Type:    "end",
		Payload: endPayload{Context: endContext{InvocationID: invocationID, RequestID: requestID}},
	})
	if err != nil {
		return nil, fmt.Errorf("encode end message: %w", err)
	}

	return append(message, 0), nil
}

// sendEnd tells the platform that a request has no more work. The first failure
// is logged and closes the connection, so later requests stop asking the
// platform to wait for a message that cannot arrive. The platform shuts the
// instance down once the connection closes.
func (c *ipcClient) sendEnd(invocationID string, requestID uint64) {
	if c.broken.Load() {
		return
	}

	message, err := encodeEnd(invocationID, requestID)
	if err != nil {
		c.fail()
		return
	}
	_ = c.write(message)
}

// write sends message with a single Write call, so concurrent messages never
// interleave.
func (c *ipcClient) write(message []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.broken.Load() {
		return errors.New("IPC connection unavailable")
	}
	err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	if err != nil {
		c.fail()
		return fmt.Errorf("set write deadline: %w", err)
	}
	n, err := c.conn.Write(message)
	if err != nil || n != len(message) {
		c.fail()
		return errors.New("IPC write failed")
	}

	return nil
}

func (c *ipcClient) fail() {
	if c.broken.CompareAndSwap(false, true) {
		log.Print("functions: Vercel IPC write failed; reporting and request completion are disabled")
		_ = c.conn.Close()
	}
}
