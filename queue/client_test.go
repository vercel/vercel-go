package queue

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func clearQueueEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{deploymentEnv, queueURLEnv, queueTokenEnv, oidcFileEnv, oidcTokenEnv, "VERCEL_REGION"} {
		t.Setenv(name, "")
	}
}

func tokenClient(t *testing.T, base string) *Client {
	t.Helper()
	c, err := NewFromToken("test-token", &ClientOptions{BaseURL: base, Region: "iad1", DeploymentMode: DeploymentUnpinned})
	must(t, err)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, got, expected any) {
	t.Helper()
	if got != expected {
		t.Errorf("got %v; want %v", got, expected)
	}
}

func wantNoRouting(t *testing.T, headers http.Header) {
	t.Helper()
	want(t, len(headers.Values("Vqs-Routing")), 0)
	want(t, len(headers.Values("Vqs-Routing-Source")), 0)
}

func writeTestBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	_, err := io.WriteString(w, body)
	if err != nil {
		t.Error(err)
	}
}

func requestBody(t *testing.T, r *http.Request) string {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	return string(data)
}

func TestSend(t *testing.T) {
	clearQueueEnv(t)
	for _, test := range []struct {
		name, body, contentType string
		status                  int
	}{
		{"json", `{"amount":3}`, jsonContent, http.StatusCreated},
		{"bytes", "\x00\xff", octetStream, http.StatusCreated},
		{"stream", "abc", "text/plain", http.StatusAccepted},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want(t, r.Method, http.MethodPost)
				want(t, r.URL.Path, "/prefix/api/v3/topic/orders-created")
				want(t, r.Header.Get("Content-Type"), test.contentType)
				want(t, r.Header.Get("Authorization"), "Bearer test-token")
				want(t, r.Header.Get("Vqs-Deployment-Id"), "dpl_test")
				wantNoRouting(t, r.Header)
				want(t, r.Header.Get("Vqs-Idempotency-Key"), "order-123")
				want(t, r.Header.Get("Vqs-Retention-Seconds"), "3600")
				want(t, r.Header.Get("Vqs-Delay-Seconds"), "2")
				want(t, r.Header.Get("X-Client"), "original")
				_, err := time.Parse(time.RFC3339Nano, r.Header.Get("Vqs-Client-Ts"))
				if err != nil {
					t.Error(err)
				}
				want(t, requestBody(t, r), test.body)
				w.WriteHeader(test.status)
				if test.status == http.StatusCreated {
					writeTestBody(t, w, `{"messageId":"msg-1"}`)
				}
			}))
			defer server.Close()
			headers := http.Header{"X-Client": {"original"}, "authorization": {"malicious"}, "vqs-routing": {"malicious"}}
			httpClient := &http.Client{Timeout: time.Second}
			c, err := NewFromToken("test-token", &ClientOptions{BaseURL: server.URL + "/prefix/", DeploymentID: "dpl_test", Headers: headers, HTTPClient: httpClient})
			must(t, err)
			headers["X-Client"][0] = "changed"
			httpClient.Timeout = time.Nanosecond
			opts := &SendOptions{IdempotencyKey: "order-123", Retention: time.Hour, Delay: 1500 * time.Millisecond}
			var result SendResult
			switch test.name {
			case "json":
				result, err = c.SendJSON(t.Context(), "orders-created", map[string]int{"amount": 3}, opts)
			case "bytes":
				result, err = c.SendBytes(t.Context(), "orders-created", []byte(test.body), opts)
			case "stream":
				opts.ContentType = test.contentType
				result, err = c.SendStream(t.Context(), "orders-created", strings.NewReader(test.body), opts)
			}
			must(t, err)
			if test.status == http.StatusCreated {
				want(t, result.MessageID, "msg-1")
			} else {
				want(t, result.MessageID, "")
			}
		})
	}
}

func TestSendBatch(t *testing.T) {
	clearQueueEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want(t, r.Method, http.MethodPost)
		want(t, r.URL.Path, "/api/v3/topic/orders/batch")
		want(t, r.Header.Get("Vqs-Deployment-Id"), "dpl_test")
		wantNoRouting(t, r.Header)
		want(t, r.Header.Get("X-Batch"), "one")
		media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Error(err)
			return
		}
		want(t, media, "multipart/mixed")
		reader := multipart.NewReader(r.Body, params["boundary"])
		for _, exp := range []struct{ body, contentType, key, delay string }{
			{`{"name":"one"}`, jsonContent, "one", "3"}, {"\x00\x01", octetStream, "two", ""},
		} {
			part, partErr := reader.NextRawPart()
			if partErr != nil {
				t.Error(partErr)
				return
			}
			data, readErr := io.ReadAll(part)
			if readErr != nil {
				t.Error(readErr)
				return
			}
			want(t, string(data), exp.body)
			want(t, part.Header.Get("Content-Type"), exp.contentType)
			want(t, part.Header.Get("Vqs-Idempotency-Key"), exp.key)
			want(t, part.Header.Get("Vqs-Delay-Seconds"), exp.delay)
		}
		_, err = reader.NextRawPart()
		if !errors.Is(err, io.EOF) {
			t.Errorf("expected EOF, got %v", err)
		}
		writeTestBody(t, w, `{"results":[{"status":"sent","messageId":"msg-1"},{"status":"failed","statusCode":503,"error":"outage","retryable":true}]}`)
	}))
	defer server.Close()
	c, err := NewFromToken("test-token", &ClientOptions{BaseURL: server.URL, DeploymentID: "dpl_test"})
	must(t, err)
	result, err := c.SendBatch(t.Context(), "orders", []BatchMessage{
		{Payload: map[string]string{"name": "one"}, Options: &SendOptions{IdempotencyKey: "one", Delay: 3 * time.Second}},
		{Body: []byte{0, 1}, Options: &SendOptions{IdempotencyKey: "two"}},
	}, &SendBatchOptions{Headers: http.Header{"X-Batch": {"one"}}})
	must(t, err)
	want(t, len(result.Results), 2)
	want(t, result.Results[0], BatchMessageResult{Status: BatchSent, MessageID: "msg-1"})
	want(t, result.Results[1], BatchMessageResult{Status: BatchFailed, StatusCode: 503, Error: "outage", Retryable: true})
	_, err = c.SendBatch(t.Context(), "orders", []BatchMessage{{Payload: "payload", Options: &SendOptions{Headers: http.Header{"X-Test": {"x\r\nVqs-Routing: pin"}}}}}, nil)
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("want ValidationError, got %v", err)
	}
}

func TestCredentials(t *testing.T) {
	clearQueueEnv(t)
	received := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("Authorization")
		writeTestBody(t, w, `{"messageId":"msg-1"}`)
	}))
	defer server.Close()
	opts := &ClientOptions{BaseURL: server.URL}
	c, err := New(opts)
	must(t, err)
	_, err = c.SendBytes(t.Context(), "orders", nil, nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want missing credentials; got %v", err)
	}
	t.Setenv(oidcTokenEnv, " environment \n")
	check := func(c *Client, token string) {
		t.Helper()
		_, sendErr := c.SendBytes(t.Context(), "orders", nil, nil)
		must(t, sendErr)
		want(t, <-received, "Bearer "+token)
	}
	check(c, "environment")
	file := filepath.Join(t.TempDir(), "token")
	err = os.WriteFile(file, []byte("file-one\n"), 0o600)
	must(t, err)
	t.Setenv(oidcFileEnv, file)
	check(c, "file-one")
	err = os.WriteFile(file, []byte("file-two"), 0o600)
	must(t, err)
	check(c, "file-two")
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	request.Header.Set(oidcHeader, " request ")
	fixed, err := NewFromRequest(request, opts)
	must(t, err)
	check(fixed, "request")
	t.Setenv(oidcFileEnv, filepath.Join(t.TempDir(), "missing"))
	_, err = c.SendBytes(t.Context(), "orders", nil, nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want token file error; got %v", err)
	}
	t.Setenv(queueURLEnv, server.URL)
	t.Setenv(queueTokenEnv, "local-broker")
	local, err := New(nil)
	must(t, err)
	check(local, "local-broker")
	// An override must not send the local broker's token to a different origin.
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected outbound request") }))
	defer other.Close()
	override, err := New(&ClientOptions{BaseURL: other.URL})
	must(t, err)
	_, err = override.SendBytes(t.Context(), "orders", nil, nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want token file error for override; got %v", err)
	}
	t.Setenv(deploymentEnv, "dpl_live")
	auto, err := New(nil)
	must(t, err)
	want(t, auto.deploymentID, "dpl_live")
	want(t, auto.routing, RoutingDefault)
	fromRequest, err := NewFromRequest(request, nil)
	must(t, err)
	want(t, fromRequest.deploymentID, "dpl_live")
	want(t, fromRequest.routing, RoutingDefault)
	deployed, err := New(opts)
	must(t, err)
	_, err = deployed.SendBytes(t.Context(), "orders", nil, nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want token file error on deployment; got %v", err)
	}
}

func TestAPIErrors(t *testing.T) {
	testCases := []struct {
		status int
		cause  error
	}{
		{400, ErrBadRequest}, {401, ErrUnauthorized}, {403, ErrForbidden}, {404, ErrMessageNotFound}, {409, ErrMessageLocked},
		{410, ErrMessageAlreadyProcessed}, {413, ErrPayloadTooLarge}, {429, ErrRateLimited}, {503, ErrServiceUnavailable},
	}
	for _, test := range testCases {
		t.Run(strconv.Itoa(test.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.Header().Set("Vqs-Error-Code", "test_code")
				w.WriteHeader(test.status)
				writeTestBody(t, w, `{"error":"service message"}`)
			}))
			defer server.Close()
			c := tokenClient(t, server.URL)
			_, err := c.ReceiveByID(t.Context(), "orders", "billing", "msg-1", nil)
			var api *APIError
			if !errors.As(err, &api) || !errors.Is(err, test.cause) {
				t.Fatalf("want APIError with %v, got %v", test.cause, err)
			}
			want(t, api.Code, "test_code")
			want(t, api.Message, "service message")
			want(t, api.RetryAfter, 7*time.Second)
		})
	}
	resp := &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(bytes.NewBufferString(`{"originalMessageId":"orig"}`))}
	err := apiError(resp, true)
	var api *APIError
	if !errors.As(err, &api) || !errors.Is(err, ErrMessageNotAvailable) {
		t.Fatalf("want duplicate error, got %v", err)
	}
	want(t, api.OriginalMessageID, "orig")
}
