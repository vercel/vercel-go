package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"
)

// CursorFallback selects where to start when there is no cursor for a shard.
type CursorFallback string

const (
	// CursorDefault lets the service choose the fallback.
	CursorDefault CursorFallback = ""
	// CursorEarliest starts with the earliest available message.
	CursorEarliest CursorFallback = "earliest"
	// CursorLatest starts with new messages.
	CursorLatest CursorFallback = "latest"
)

const (
	maxVisibility   = time.Hour
	maxDeliveryBody = 100 << 20
)

// ReceiveOptions configures a pull request.
type ReceiveOptions struct {
	// VisibilityTimeout defaults to the service's visibility timeout.
	VisibilityTimeout time.Duration
	// BatchSize is the maximum number of messages to receive (default 1, maximum 10).
	BatchSize      int
	CursorFallback CursorFallback
}

// ReceiveByIDOptions configures a request to receive a particular message.
type ReceiveByIDOptions struct {
	// VisibilityTimeout defaults to the service's visibility timeout.
	VisibilityTimeout time.Duration
}

// Delivery is a buffered message with a lease. The caller owns settlement:
// Ack acknowledges the message, and ChangeVisibility updates the lease.
// Low-level deliveries do not automatically renew their leases.
type Delivery struct {
	Message

	client *Client
	lease  leaseTarget
}

type leaseTarget struct{ region, topic, group, receipt string }

func newDelivery(c *Client, m Message, receipt string) *Delivery {
	return &Delivery{Message: m, client: c, lease: leaseTarget{region: m.Region, topic: m.Topic, group: m.ConsumerGroup, receipt: receipt}}
}

// Receive leases available messages. It returns nil, nil when none are available.
func (c *Client) Receive(ctx context.Context, topic, consumerGroup string, options *ReceiveOptions) ([]*Delivery, error) {
	opts := ReceiveOptions{}
	if options != nil {
		opts = *options
	}
	err := validateReceive(opts)
	if err != nil {
		return nil, err
	}
	return c.receive(ctx, receiveTarget{topic: topic, group: consumerGroup}, opts)
}

// ReceiveByID leases the identified message for the consumer group.
func (c *Client) ReceiveByID(ctx context.Context, topic, consumerGroup, messageID string, options *ReceiveByIDOptions) (*Delivery, error) {
	return c.receiveByID(ctx, receiveTarget{topic: topic, group: consumerGroup, id: messageID}, options)
}

type receiveTarget struct{ region, topic, group, id string }

func (c *Client) receiveByID(ctx context.Context, target receiveTarget, options *ReceiveByIDOptions) (*Delivery, error) {
	opts := ReceiveOptions{BatchSize: 1}
	if target.id == "" || target.id == "." || target.id == ".." {
		return nil, invalid("messageID", "must identify a message")
	}
	if options != nil {
		err := validateVisibility("ReceiveByIDOptions.VisibilityTimeout", options.VisibilityTimeout)
		if err != nil {
			return nil, err
		}
		opts.VisibilityTimeout = options.VisibilityTimeout
	}
	deliveries, err := c.receive(ctx, target, opts)
	if err != nil {
		return nil, err
	}
	if len(deliveries) == 0 {
		return nil, ErrMessageNotFound
	}
	if deliveries[0].ID != target.id {
		return nil, fmt.Errorf("%w: received unexpected message ID", ErrMessageCorrupted)
	}
	return deliveries[0], nil
}

func validateVisibility(field string, duration time.Duration) error {
	if duration < 0 || duration > maxVisibility {
		return invalid(field, "must be between zero and one hour")
	}
	return nil
}

func validateReceive(opts ReceiveOptions) error {
	err := validateVisibility("ReceiveOptions.VisibilityTimeout", opts.VisibilityTimeout)
	if err != nil {
		return err
	}
	if opts.BatchSize < 0 || opts.BatchSize > 10 {
		return invalid("ReceiveOptions.BatchSize", "must be between 1 and 10, or zero for the default")
	}
	if !validCursor(opts.CursorFallback) {
		return invalid("ReceiveOptions.CursorFallback", "must be earliest or latest")
	}
	return nil
}

func validCursor(value CursorFallback) bool {
	return value == CursorDefault || value == CursorEarliest || value == CursorLatest
}

func (c *Client) receive(ctx context.Context, target receiveTarget, opts ReceiveOptions) ([]*Delivery, error) {
	err := validateTopic("topic", target.topic)
	if err != nil {
		return nil, err
	}
	if !groupPattern.MatchString(target.group) {
		return nil, invalid("consumerGroup", "must contain only letters, digits, underscores, or hyphens")
	}
	if target.region == "" {
		target.region = c.region
	}
	headers := make(http.Header)
	headers.Set("Accept", multipartMixed)
	if opts.VisibilityTimeout != 0 {
		headers.Set("Vqs-Visibility-Timeout-Seconds", strconv.FormatInt(wholeSeconds(opts.VisibilityTimeout), 10))
	}
	path := []string{target.topic, "consumer", target.group}
	if target.id != "" {
		path = append(path, "id", target.id)
	} else {
		if opts.BatchSize != 0 {
			headers.Set("Vqs-Max-Messages", strconv.Itoa(opts.BatchSize))
		}
		if opts.CursorFallback != CursorDefault {
			headers.Set("Vqs-Cursor-Fallback", string(opts.CursorFallback))
		}
	}
	sentAt := time.Now()
	resp, err := c.request(ctx, queueRequest{method: http.MethodPost, region: target.region, path: path, headers: headers, selectQueue: true, byID: target.id != ""})
	if err != nil {
		return nil, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	deadline := time.Time{}
	if opts.VisibilityTimeout != 0 {
		deadline = sentAt.Add(time.Duration(wholeSeconds(opts.VisibilityTimeout)) * time.Second)
	}
	return c.readDeliveries(resp, target, max(1, opts.BatchSize), deadline)
}

func (c *Client) readDeliveries(resp *http.Response, target receiveTarget, count int, deadline time.Time) ([]*Delivery, error) {
	media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != multipartMixed || params["boundary"] == "" {
		return nil, fmt.Errorf("%w: expected a multipart/mixed response", ErrMessageCorrupted)
	}
	reader := multipart.NewReader(resp.Body, params["boundary"])
	deliveries := make([]*Delivery, 0, count)
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: read multipart delivery: %w", ErrMessageCorrupted, err)
		}
		if len(deliveries) >= count {
			return nil, fmt.Errorf("%w: received more messages than requested", ErrMessageCorrupted)
		}
		h := http.Header(part.Header)
		m := Message{ID: h.Get("Vqs-Message-Id"), Topic: target.topic, ConsumerGroup: target.group, Region: target.region, VisibilityDeadline: deadline, ContentType: contentTypeOrDefault(h.Get("Content-Type"))}
		receipt := h.Get("Vqs-Receipt-Handle")
		if m.ID == "" || h.Get("Vqs-Timestamp") == "" || !validReceipt(receipt) {
			return nil, fmt.Errorf("%w: missing or invalid message ID, timestamp, or receipt handle", ErrMessageCorrupted)
		}
		err = parseMetadata(&m, h.Get("Vqs-Delivery-Count"), h.Get("Vqs-Timestamp"), h.Get("Vqs-Expires-At"), "")
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMessageCorrupted, err)
		}
		m.Body, err = readDeliveryBody(part, maxDeliveryBody)
		if err != nil {
			return nil, fmt.Errorf("%w: read delivery body: %w", ErrMessageCorrupted, err)
		}
		deliveries = append(deliveries, newDelivery(c, m, receipt))
	}
	if len(deliveries) == 0 {
		return nil, fmt.Errorf("%w: empty multipart delivery", ErrMessageCorrupted)
	}
	return deliveries, nil
}

func readDeliveryBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read bounded payload: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, ErrPayloadTooLarge
	}
	return data, nil
}

func validReceipt(value string) bool { return value != "" && value != "." && value != ".." }

func parseMetadata(m *Message, count, created, expires, deadline string) error {
	m.DeliveryCount = 1
	if count != "" {
		value, err := strconv.Atoi(count)
		if err != nil {
			return fmt.Errorf("invalid delivery count %q", count)
		}
		m.DeliveryCount = max(1, value)
	}
	for _, field := range []struct {
		raw, name string
		dst       *time.Time
	}{
		{created, "creation timestamp", &m.CreatedAt}, {expires, "expiration timestamp", &m.ExpiresAt}, {deadline, "visibility deadline", &m.VisibilityDeadline},
	} {
		if field.raw == "" {
			continue
		}
		value, err := time.Parse(time.RFC3339Nano, field.raw)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", field.name, err)
		}
		*field.dst = value
	}
	return nil
}

func contentTypeOrDefault(contentType string) string {
	if contentType != "" {
		return contentType
	}
	return octetStream
}

// Ack acknowledges the message for its consumer group.
func (d *Delivery) Ack(ctx context.Context) error { return d.settle(ctx, http.MethodDelete, 0) }

// ChangeVisibility sets the remaining visibility timeout. Zero releases the lease immediately.
func (d *Delivery) ChangeVisibility(ctx context.Context, delay time.Duration) error {
	err := validateVisibility("delay", delay)
	if err != nil {
		return err
	}
	return d.settle(ctx, http.MethodPatch, delay)
}

// Close releases local resources without acknowledging the message. Buffered
// deliveries have no open body, so Close is a no-op.
func (d *Delivery) Close() error { return nil }

func (d *Delivery) settle(ctx context.Context, method string, delay time.Duration) error {
	if d == nil || d.client == nil {
		return invalid("delivery", "must come from Receive or ReceiveByID")
	}
	headers := make(http.Header)
	var body io.Reader
	if method == http.MethodPatch {
		headers.Set("Content-Type", jsonContent)
		body = bytes.NewBufferString(`{"visibilityTimeoutSeconds":` + strconv.FormatInt(wholeSeconds(delay), 10) + `}`)
	}
	// VQS uses the receipt handle to route lease operations, not the message ID.
	resp, err := d.client.request(ctx, queueRequest{method: method, region: d.lease.region, path: []string{d.lease.topic, "consumer", d.lease.group, "lease", d.lease.receipt}, headers: headers, body: body})
	if err != nil {
		return err
	}
	defer closeBody(resp.Body)
	_, err = io.Copy(io.Discard, resp.Body)
	if err != nil {
		return fmt.Errorf("read settlement response: %w", err)
	}
	return nil
}
