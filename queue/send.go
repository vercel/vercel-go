package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// SendOptions configures a message before publishing it.
type SendOptions struct {
	IdempotencyKey string
	// Retention defaults to the service's retention period. Nonzero values must be between 1 minute and 7 days.
	Retention time.Duration
	// Delay defaults to immediate delivery. It cannot exceed the retention period.
	Delay time.Duration
	// ContentType overrides application/octet-stream for SendBytes and SendStream.
	ContentType string
	Headers     http.Header
}

// SendResult reports the outcome of publishing a message.
type SendResult struct {
	// MessageID is empty when the service accepted the message for deferred processing (HTTP 202).
	MessageID string `json:"messageId"`
}

// BatchMessage describes a single entry in SendBatch. Set Body for raw bytes;
// otherwise set Payload to a value to JSON-encode. To send JSON null, use
// json.RawMessage("null") or a typed nil pointer.
type BatchMessage struct {
	Payload any
	Body    []byte
	Options *SendOptions
}

// SendBatchOptions configures the batch request as a whole.
type SendBatchOptions struct {
	Headers http.Header
}

// BatchStatus is the outcome for one message in a successful batch response.
type BatchStatus string

const (
	// BatchSent means the service assigned a message ID.
	BatchSent BatchStatus = "sent"
	// BatchDeferred means the service accepted the message but did not assign an ID yet.
	BatchDeferred BatchStatus = "deferred"
	// BatchFailed means the service rejected the message.
	BatchFailed BatchStatus = "failed"
)

// BatchMessageResult is the result for a single message in a batch.
type BatchMessageResult struct {
	Status     BatchStatus `json:"status"`
	MessageID  string      `json:"messageId"`
	StatusCode int         `json:"statusCode"`
	Error      string      `json:"error"`
	Retryable  bool        `json:"retryable"`
}

// SendBatchResult reports individual outcomes in the same order as the input.
type SendBatchResult struct {
	Results []BatchMessageResult `json:"results"`
}

// SendJSON publishes a JSON-encoded value.
func (c *Client) SendJSON(ctx context.Context, topic string, payload any, options *SendOptions) (SendResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return SendResult{}, fmt.Errorf("encode message as JSON: %w", err)
	}
	return c.send(ctx, topic, bytes.NewReader(data), jsonContent, options)
}

// SendBytes publishes raw bytes.
func (c *Client) SendBytes(ctx context.Context, topic string, payload []byte, options *SendOptions) (SendResult, error) {
	return c.send(ctx, topic, bytes.NewReader(payload), octetStream, options)
}

// SendStream publishes a reader without buffering it. If body implements io.Closer,
// the HTTP transport may close it after making the request.
func (c *Client) SendStream(ctx context.Context, topic string, body io.Reader, options *SendOptions) (SendResult, error) {
	if body == nil {
		return SendResult{}, invalid("body", "must not be nil")
	}
	return c.send(ctx, topic, body, octetStream, options)
}

func (c *Client) send(ctx context.Context, topic string, body io.Reader, contentType string, options *SendOptions) (SendResult, error) {
	err := validateTopic("topic", topic)
	if err != nil {
		return SendResult{}, err
	}
	headers, err := sendHeaders(contentType, options)
	if err != nil {
		return SendResult{}, err
	}
	resp, err := c.request(ctx, queueRequest{method: http.MethodPost, path: []string{topic}, headers: headers, body: body, selectQueue: true})
	if err != nil {
		return SendResult{}, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusAccepted {
		return SendResult{}, nil
	}
	var result SendResult
	err = json.NewDecoder(resp.Body).Decode(&result)
	if err != nil {
		return SendResult{}, fmt.Errorf("decode send result: %w", err)
	}
	if result.MessageID == "" {
		return SendResult{}, fmt.Errorf("%w: send response is missing messageId", ErrMessageCorrupted)
	}
	return result, nil
}

// SendBatch publishes 1–100 messages to a topic. A request-level error can occur
// after the service accepts messages. Set an idempotency key on each message
// from the first attempt if the application needs to retry the batch.
func (c *Client) SendBatch(ctx context.Context, topic string, messages []BatchMessage, options *SendBatchOptions) (SendBatchResult, error) {
	err := validateTopic("topic", topic)
	if err != nil {
		return SendBatchResult{}, err
	}
	if len(messages) == 0 || len(messages) > 100 {
		return SendBatchResult{}, invalid("messages", "must contain between 1 and 100 entries")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i, message := range messages {
		partErr := writeBatchPart(writer, message)
		if partErr != nil {
			return SendBatchResult{}, fmt.Errorf("messages[%d]: %w", i, partErr)
		}
	}
	err = writer.Close()
	if err != nil {
		return SendBatchResult{}, fmt.Errorf("finish queue batch: %w", err)
	}
	headers := make(http.Header)
	if options != nil {
		copyCustomHeaders(headers, options.Headers)
	}
	headers.Set("Content-Type", mime.FormatMediaType(multipartMixed, map[string]string{"boundary": writer.Boundary()}))
	resp, err := c.request(ctx, queueRequest{method: http.MethodPost, path: []string{topic, "batch"}, headers: headers, body: bytes.NewReader(body.Bytes()), selectQueue: true})
	if err != nil {
		return SendBatchResult{}, err
	}
	defer closeBody(resp.Body)
	var result SendBatchResult
	err = json.NewDecoder(resp.Body).Decode(&result)
	if err != nil {
		return SendBatchResult{}, fmt.Errorf("decode batch result: %w", err)
	}
	if len(result.Results) != len(messages) {
		return SendBatchResult{}, fmt.Errorf("%w: batch returned %d results for %d messages", ErrMessageCorrupted, len(result.Results), len(messages))
	}
	return result, nil
}

func writeBatchPart(writer *multipart.Writer, message BatchMessage) error {
	data, contentType := message.Body, octetStream
	if data != nil && message.Payload != nil {
		return invalid("BatchMessage.Body", "cannot be combined with Payload")
	}
	if data == nil {
		if message.Payload == nil {
			return invalid("BatchMessage.Payload", "set Payload or Body")
		}
		encoded, err := json.Marshal(message.Payload)
		if err != nil {
			return fmt.Errorf("encode message as JSON: %w", err)
		}
		data, contentType = encoded, jsonContent
	}
	headers, err := sendHeaders(contentType, message.Options)
	if err != nil {
		return err
	}
	// multipart.Writer writes headers verbatim, unlike net/http's header writer.
	for key, values := range headers {
		if !validHeaderName(key) {
			return invalid("SendOptions.Headers", "invalid header name")
		}
		for _, value := range values {
			if !validHeaderValue(value) {
				return invalid("SendOptions.Headers", "invalid header value")
			}
		}
	}
	part, err := writer.CreatePart(textproto.MIMEHeader(headers))
	if err != nil {
		return fmt.Errorf("create queue batch part: %w", err)
	}
	_, err = part.Write(data)
	if err != nil {
		return fmt.Errorf("write queue batch part: %w", err)
	}
	return nil
}

func sendHeaders(contentType string, options *SendOptions) (http.Header, error) {
	headers := make(http.Header)
	if options != nil {
		if contentType != jsonContent && options.ContentType != "" {
			contentType = options.ContentType
		}
		if len(options.IdempotencyKey) > 256 || !validHeaderValue(options.IdempotencyKey) {
			return nil, invalid("SendOptions.IdempotencyKey", "must be a valid header value of at most 256 bytes")
		}
		if options.Retention != 0 && (options.Retention < time.Minute || options.Retention > 7*24*time.Hour) {
			return nil, invalid("SendOptions.Retention", "must be between 1 minute and 7 days")
		}
		if options.Delay < 0 || options.Delay > 7*24*time.Hour || (options.Retention != 0 && options.Delay > options.Retention) {
			return nil, invalid("SendOptions.Delay", "must be nonnegative and cannot exceed the retention period or 7 days")
		}
		copyCustomHeaders(headers, options.Headers)
		if options.IdempotencyKey != "" {
			headers.Set("Vqs-Idempotency-Key", options.IdempotencyKey)
		}
		if options.Retention != 0 {
			headers.Set("Vqs-Retention-Seconds", strconv.FormatInt(wholeSeconds(options.Retention), 10))
		}
		if options.Delay != 0 {
			headers.Set("Vqs-Delay-Seconds", strconv.FormatInt(wholeSeconds(options.Delay), 10))
		}
	}
	_, _, err := mime.ParseMediaType(contentType)
	if err != nil || !validHeaderValue(contentType) {
		return nil, invalid("SendOptions.ContentType", "must be a valid media type")
	}
	headers.Set("Content-Type", contentType)
	return headers, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", r) {
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(value string) bool {
	for i := range len(value) {
		if (value[i] < ' ' && value[i] != '\t') || value[i] == 127 {
			return false
		}
	}
	return true
}

func wholeSeconds(duration time.Duration) int64 {
	seconds := int64(duration / time.Second)
	if duration%time.Second > 0 {
		seconds++
	}
	return seconds
}
