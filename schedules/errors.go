package schedules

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
	// ErrNotFound reports a schedule that does not exist in its namespace.
	ErrNotFound = errors.New("schedules: schedule not found")
	// ErrAlreadyExists reports a schedule name already taken in its namespace.
	ErrAlreadyExists = errors.New("schedules: schedule already exists")
	// ErrRateLimited reports a request rejected for exceeding service limits.
	// APIError.RetryAfter holds the delay the service asked for.
	ErrRateLimited = errors.New("schedules: rate limited")
	// ErrInvalidInput reports input the client rejected before sending a
	// request.
	ErrInvalidInput = errors.New("schedules: invalid input")
)

// APIError reports a request the Schedules API rejected.
//
// errors.Is matches it against ErrNotFound, ErrAlreadyExists, and
// ErrRateLimited. Branch on Code for the other conditions.
type APIError struct {
	// StatusCode is the HTTP status of the response.
	StatusCode int
	// Code is the machine-readable error code, such as "not_found" or
	// "static_schedule". The API may add codes.
	Code string
	// Message describes the error.
	Message string
	// RetryAfter is how long the service asked the caller to wait before
	// retrying, from the Retry-After header, or zero.
	RetryAfter time.Duration
}

// Error returns the error code and message.
func (e *APIError) Error() string {
	if e.Code == "" {
		return "schedules: " + e.Message
	}

	return fmt.Sprintf("schedules: %s: %s", e.Code, e.Message)
}

// Unwrap returns the sentinel error for Code, or nil for a code without one.
func (e *APIError) Unwrap() error {
	switch e.Code {
	case "not_found":
		return ErrNotFound
	case "schedule_already_exists":
		return ErrAlreadyExists
	case "rate_limited":
		return ErrRateLimited
	default:
		return nil
	}
}

// ValidationError reports input the client rejected before sending a request.
type ValidationError struct {
	// Parameter names the argument, options field, or environment variable at
	// fault, such as "name" or "CreateOptions.Jitter".
	Parameter string
	// Message describes the problem.
	Message string
}

// Error returns the message.
func (e *ValidationError) Error() string {
	return e.Message
}

// Unwrap reports every rejected input as ErrInvalidInput.
func (e *ValidationError) Unwrap() error {
	return ErrInvalidInput
}

func newValidationError(parameter string, message string) error {
	return &ValidationError{Parameter: parameter, Message: message}
}

func responseError(res *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(res.Body, maximumErrorBodySize))
	if err != nil {
		return fmt.Errorf("schedules: read error response: %w", err)
	}

	apiErr := &APIError{StatusCode: res.StatusCode}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		apiErr.Code = envelope.Error.Code
		apiErr.Message = envelope.Error.Message
	}
	if apiErr.Message == "" {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(res.StatusCode)
	}
	// A proxy can strip the JSON envelope, and these statuses mean one thing
	if apiErr.Code == "" {
		switch res.StatusCode {
		case http.StatusNotFound:
			apiErr.Code = "not_found"
		case http.StatusTooManyRequests:
			apiErr.Code = "rate_limited"
		}
	}

	// The API sends seconds, and an HTTP date is ignored, as in @vercel/schedules
	seconds, err := strconv.Atoi(strings.TrimSpace(res.Header.Get("Retry-After")))
	if err == nil && seconds > 0 {
		apiErr.RetryAfter = time.Duration(seconds) * time.Second
	}

	return apiErr
}
