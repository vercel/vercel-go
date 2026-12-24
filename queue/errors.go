package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrUnauthorized reports missing or rejected credentials.
	ErrUnauthorized = errors.New("queue credentials missing or invalid")
	// ErrForbidden reports that the credentials do not grant access.
	ErrForbidden = errors.New("queue access denied")
	// ErrBadRequest reports invalid parameters.
	ErrBadRequest = errors.New("invalid queue request")
	// ErrPayloadTooLarge reports that the service rejected the payload size.
	ErrPayloadTooLarge = errors.New("queue payload too large")
	// ErrRateLimited reports that the service is throttling requests.
	ErrRateLimited = errors.New("queue rate limited")
	// ErrMessageNotFound reports that the message or lease does not exist.
	ErrMessageNotFound = errors.New("queue message not found")
	// ErrMessageNotAvailable reports a duplicate message or an inactive lease.
	ErrMessageNotAvailable = errors.New("queue message not available")
	// ErrMessageAlreadyProcessed reports that this consumer group has already processed the message.
	ErrMessageAlreadyProcessed = errors.New("queue message already processed")
	// ErrMessageLocked reports that the message already has an active lease.
	ErrMessageLocked = errors.New("queue message locked")
	// ErrMessageCorrupted reports malformed delivery metadata or payload framing.
	ErrMessageCorrupted = errors.New("queue message corrupted")
	// ErrInvalidCallback reports a malformed queue CloudEvent.
	ErrInvalidCallback = errors.New("invalid queue callback")
	// ErrServiceUnavailable reports a temporary failure in the service.
	ErrServiceUnavailable = errors.New("queue service unavailable")
)

// ValidationError reports an argument the client rejected before making a request.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

// Unwrap allows validation failures to match ErrBadRequest.
func (e *ValidationError) Unwrap() error { return ErrBadRequest }

func invalid(field, message string) error { return &ValidationError{Field: field, Message: message} }

// APIError reports a rejected Vercel Queues request.
type APIError struct {
	Code       string
	Message    string
	StatusCode int
	RetryAfter time.Duration
	// OriginalMessageID identifies the original message when a duplicate cannot be fetched.
	OriginalMessageID string
	cause             error
}

func (e *APIError) Error() string {
	message := e.Message
	if message == "" {
		message = http.StatusText(e.StatusCode)
	}
	if e.Code != "" {
		message = e.Code + ": " + message
	}
	return fmt.Sprintf("queue API (HTTP %d): %s", e.StatusCode, message)
}

// Unwrap maps the response to a stable error for errors.Is.
func (e *APIError) Unwrap() error {
	if e.cause != nil {
		return e.cause
	}
	switch e.StatusCode {
	case http.StatusBadRequest:
		return ErrBadRequest
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrMessageNotFound
	case http.StatusConflict:
		return ErrMessageNotAvailable
	case http.StatusGone:
		return ErrMessageAlreadyProcessed
	case http.StatusRequestEntityTooLarge:
		return ErrPayloadTooLarge
	case http.StatusTooManyRequests:
		return ErrRateLimited
	}
	if e.StatusCode >= 500 {
		return ErrServiceUnavailable
	}
	return nil
}

func apiError(resp *http.Response, receiveByID bool) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var body struct {
		Message           string          `json:"message"`
		Code              string          `json:"code"`
		Error             json.RawMessage `json:"error"`
		OriginalMessageID string          `json:"originalMessageId"`
	}
	message := strings.TrimSpace(string(data))
	if json.Unmarshal(data, &body) == nil {
		var nested struct {
			Code              string `json:"code"`
			Message           string `json:"message"`
			OriginalMessageID string `json:"originalMessageId"`
		}
		var legacy string
		if json.Unmarshal(body.Error, &legacy) != nil {
			_ = json.Unmarshal(body.Error, &nested)
		}
		for _, candidate := range []string{body.Message, nested.Message, legacy} {
			if candidate != "" {
				message = candidate
				break
			}
		}
		if body.Code == "" {
			body.Code = nested.Code
		}
		if body.OriginalMessageID == "" {
			body.OriginalMessageID = nested.OriginalMessageID
		}
	}
	code := resp.Header.Get("Vqs-Error-Code")
	if code == "" {
		code = body.Code
	}
	err := &APIError{Code: code, StatusCode: resp.StatusCode, Message: message,
		RetryAfter: retryDelay(resp.Header.Get("Retry-After")), OriginalMessageID: body.OriginalMessageID}
	if receiveByID && resp.StatusCode == http.StatusConflict && body.OriginalMessageID == "" && !strings.HasPrefix(err.Code, "routing_") {
		err.cause = ErrMessageLocked
	}
	return err
}

func retryDelay(value string) time.Duration {
	seconds, err := strconv.ParseInt(value, 10, 32)
	if err == nil {
		return max(0, time.Duration(seconds)*time.Second)
	}
	when, err := http.ParseTime(value)
	if err == nil {
		return max(0, time.Until(when))
	}
	return 0
}
