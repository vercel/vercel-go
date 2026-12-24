package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// ListenOptions configures a push subscriber.
type ListenOptions struct {
	// Addr overrides the listen address, which defaults to $PORT or :8080.
	Addr string
	// VisibilityTimeout defaults to five minutes. Nonzero values must be between 30 seconds and one hour.
	VisibilityTimeout time.Duration
	// ShutdownTimeout is how long ListenAndServe waits for active handlers after
	// cancellation. It defaults to 30 seconds.
	ShutdownTimeout time.Duration
}

const (
	binaryEvent       = "com.vercel.queue.v2beta"
	structuredEvent   = "com.vercel.queue.v1beta"
	structuredContent = "application/cloudevents+json"
	maxInlineBody     = 100 << 20
	maxStructuredBody = 64 << 10
)

// ListenAndServe accepts Queue CloudEvents on any path. Use a context canceled
// by SIGTERM to stop accepting connections and drain active handlers.
// The server is intended for trusted Vercel subscriber ingress, not direct public access.
func (c *Client) ListenAndServe(ctx context.Context, handler Handler, options *ListenOptions) error {
	opts, err := listenOptions(handler, options)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil //nolint:nilerr // cancellation is a normal shutdown
	}
	addr := opts.Addr
	if addr == "" {
		port := os.Getenv("PORT")
		if port == "" {
			port = "8080"
		}
		addr = ":" + port
	}
	var netConfig net.ListenConfig
	listener, err := netConfig.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for queue callbacks: %w", err)
	}
	server := &http.Server{Handler: c.callbackHandler(handler, opts), ReadHeaderTimeout: 10 * time.Second}
	return serveSubscriber(ctx, server, listener, opts.ShutdownTimeout)
}

func serveSubscriber(ctx context.Context, server *http.Server, listener net.Listener, shutdownTimeout time.Duration) error {
	stopped := make(chan struct{})
	drained := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
			defer cancel()
			shutdownErr := server.Shutdown(shutdownCtx)
			if shutdownErr != nil {
				_ = server.Close()
			}
			drained <- shutdownErr
		case <-stopped:
			drained <- nil
		}
	}()
	err := server.Serve(listener)
	// A completed shutdown closes the listener before waiting for active handlers.
	close(stopped)
	drainErr := <-drained
	if drainErr != nil {
		return fmt.Errorf("drain queue listener: %w", drainErr)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("serve queue callbacks: %w", err)
	}
	return nil
}

// HTTPHandler creates a callback handler for use behind trusted subscriber
// ingress. It trusts platform-provided CloudEvent metadata and the incoming
// X-Vercel-Oidc-Token; it does not authenticate arbitrary public requests.
// Invalid handler or options are returned as HTTP 500 on requests.
func (c *Client) HTTPHandler(handler Handler, options *ListenOptions) http.Handler {
	opts, err := listenOptions(handler, options)
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		})
	}
	return c.callbackHandler(handler, opts)
}

func listenOptions(handler Handler, options *ListenOptions) (ListenOptions, error) {
	if handler == nil {
		return ListenOptions{}, invalid("handler", "must not be nil")
	}
	opts := ListenOptions{}
	if options != nil {
		opts = *options
	}
	if opts.VisibilityTimeout == 0 {
		opts.VisibilityTimeout = defaultVisibility
	}
	if opts.VisibilityTimeout < minProcessingVisibility || opts.VisibilityTimeout > maxVisibility {
		return ListenOptions{}, invalid("ListenOptions.VisibilityTimeout", "must be between 30 seconds and one hour")
	}
	if opts.ShutdownTimeout < 0 {
		return ListenOptions{}, invalid("ListenOptions.ShutdownTimeout", "must be positive")
	}
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = 30 * time.Second
	}
	return opts, nil
}

func (c *Client) callbackHandler(handler Handler, opts ListenOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "expected POST", http.StatusMethodNotAllowed)
			return
		}
		ctx := r.Context()
		if token := strings.TrimSpace(r.Header.Get(oidcHeader)); token != "" {
			ctx = context.WithValue(ctx, requestTokenKey{}, token)
		}
		delivery, err := c.callbackDelivery(ctx, w, r, opts.VisibilityTimeout)
		if err != nil {
			var tooLarge *http.MaxBytesError
			switch {
			case errors.As(err, &tooLarge):
				http.Error(w, "queue callback body too large", http.StatusRequestEntityTooLarge)
			case errors.Is(err, ErrInvalidCallback):
				http.Error(w, ErrInvalidCallback.Error(), http.StatusBadRequest)
			case alreadyHandled(err):
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "queue callback could not retrieve the message", http.StatusInternalServerError)
			}
			return
		}
		err = processDelivery(ctx, delivery, handler, opts.VisibilityTimeout, false)
		var settlement *settlementError
		if err != nil && (!errors.As(err, &settlement) || !alreadyHandled(settlement)) {
			http.Error(w, "queue callback could not process the message", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

func alreadyHandled(err error) bool {
	var api *APIError
	if !errors.As(err, &api) || strings.HasPrefix(api.Code, "routing_") || api.Code == "concurrency_coalesced_pending" {
		return false
	}
	return api.StatusCode == http.StatusConflict || api.StatusCode == http.StatusGone
}

func (c *Client) callbackDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, visibility time.Duration) (*Delivery, error) {
	m, receipt, err := parseCallback(w, r)
	if err != nil {
		return nil, err
	}
	err = validateTopic("topic", m.Topic)
	if err != nil || !groupPattern.MatchString(m.ConsumerGroup) || m.ID == "" || m.ID == "." || m.ID == ".." {
		return nil, fmt.Errorf("%w: invalid topic, consumer group, or message ID", ErrInvalidCallback)
	}
	if m.Region != "" && !regionPattern.MatchString(m.Region) {
		return nil, fmt.Errorf("%w: invalid region", ErrInvalidCallback)
	}
	if m.Region == "" {
		m.Region = c.region
	}
	if receipt == "" {
		return c.receiveByID(ctx, receiveTarget{region: m.Region, topic: m.Topic, group: m.ConsumerGroup, id: m.ID}, &ReceiveByIDOptions{VisibilityTimeout: visibility})
	}
	if !validReceipt(receipt) {
		return nil, fmt.Errorf("%w: invalid receipt handle", ErrInvalidCallback)
	}
	return newDelivery(c, m, receipt), nil
}

func parseCallback(w http.ResponseWriter, r *http.Request) (Message, string, error) {
	h := r.Header
	if h.Get("Ce-Type") == binaryEvent {
		m := Message{ID: h.Get("Ce-Vqsmessageid"), Topic: h.Get("Ce-Vqsqueuename"), ConsumerGroup: h.Get("Ce-Vqsconsumergroup"), Region: h.Get("Ce-Vqsregion"), ContentType: contentTypeOrDefault(h.Get("Content-Type"))}
		receipt := h.Get("Ce-Vqsreceipthandle")
		if receipt != "" {
			metadataErr := parseMetadata(&m, h.Get("Ce-Vqsdeliverycount"), h.Get("Ce-Vqscreatedat"), h.Get("Ce-Vqsexpiresat"), h.Get("Ce-Vqsvisibilitydeadline"))
			if metadataErr != nil {
				return Message{}, "", fmt.Errorf("%w: %w", ErrInvalidCallback, metadataErr)
			}
			if m.CreatedAt.IsZero() {
				m.CreatedAt = time.Now().UTC()
			}
			body := r.Body
			if body == nil {
				body = http.NoBody
			}
			payload, err := readCallbackBody(w, body, maxInlineBody)
			if err != nil {
				return Message{}, "", err
			}
			m.Body = payload
		}
		return m, receipt, nil
	}
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || media != structuredContent || r.Body == nil {
		return Message{}, "", fmt.Errorf("%w: unsupported CloudEvent type or content type", ErrInvalidCallback)
	}
	body, err := readCallbackBody(w, r.Body, maxStructuredBody)
	if err != nil {
		return Message{}, "", err
	}
	var event struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Source string `json:"source"`
		Data   struct {
			ID    string `json:"messageId"`
			Topic string `json:"queueName"`
			Group string `json:"consumerGroup"`
		} `json:"data"`
	}
	err = json.Unmarshal(body, &event)
	if err != nil {
		return Message{}, "", fmt.Errorf("%w: %w", ErrInvalidCallback, err)
	}
	if event.Type != structuredEvent || event.ID == "" || event.Source == "" {
		return Message{}, "", fmt.Errorf("%w: missing or invalid CloudEvent fields", ErrInvalidCallback)
	}
	return Message{ID: event.Data.ID, Topic: event.Data.Topic, ConsumerGroup: event.Data.Group}, "", nil
}

func readCallbackBody(w http.ResponseWriter, body io.ReadCloser, limit int64) ([]byte, error) {
	limited := http.MaxBytesReader(w, body, limit)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: read CloudEvent: %w", ErrInvalidCallback, err)
	}
	return data, nil
}
