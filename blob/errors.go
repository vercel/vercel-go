package blob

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
	// ErrAccess reports invalid credentials or denied access
	ErrAccess = errors.New("access denied")
	// ErrContentTypeNotAllowed reports an upload rejected by its client token policy
	ErrContentTypeNotAllowed = errors.New("content type not allowed")
	// ErrPathnameMismatch reports an upload pathname outside its client token policy
	ErrPathnameMismatch = errors.New("pathname mismatch")
	// ErrClientTokenExpired reports an expired client upload token
	ErrClientTokenExpired = errors.New("client token expired")
	// ErrFileTooLarge reports an upload larger than its client token policy
	ErrFileTooLarge = errors.New("file too large")
	// ErrStoreNotFound reports an unknown Blob store
	ErrStoreNotFound = errors.New("store not found")
	// ErrStoreSuspended reports a suspended Blob store
	ErrStoreSuspended = errors.New("store suspended")
	// ErrNotFound reports a missing blob
	ErrNotFound = errors.New("blob not found")
	// ErrNotModified reports an If-None-Match hit, which leaves metadata readable and the body empty
	ErrNotModified = errors.New("not modified")
	// ErrServiceUnavailable reports a temporary service failure
	ErrServiceUnavailable = errors.New("service unavailable")
	// ErrRateLimited reports a request rejected for exceeding service limits
	ErrRateLimited = errors.New("rate limited")
	// ErrRequestAborted reports cancellation through the request context
	ErrRequestAborted = errors.New("request aborted")
	// ErrPreconditionFailed reports an ETag mismatch
	ErrPreconditionFailed = errors.New("precondition failed")
	// ErrInvalidInput reports input the client rejected before sending a request
	ErrInvalidInput = errors.New("invalid input")
	// ErrUnknown reports an error Vercel did not classify
	ErrUnknown = errors.New("unknown error")
)

// APIError reports a rejected Vercel Blob API response
//
// Conditions worth branching on have a more specific type that embeds this one
type APIError struct {
	Code       string
	Message    string
	StatusCode int
	RetryAfter time.Duration
}

// Error returns the service message with its Blob error code
func (e *APIError) Error() string {
	message := strings.TrimSpace(e.Message)
	if message == "" {
		message = http.StatusText(e.StatusCode)
	}
	if e.Code == "" {
		return message
	}
	if message == "" {
		return e.Code
	}

	return fmt.Sprintf("%s: %s", e.Code, message)
}

// Unwrap maps service codes to stable errors for errors.Is
func (e *APIError) Unwrap() error {
	switch e.Code {
	case "forbidden":
		return ErrAccess
	case "content_type_not_allowed":
		return ErrContentTypeNotAllowed
	case "client_token_pathname_mismatch":
		return ErrPathnameMismatch
	case "client_token_expired":
		return ErrClientTokenExpired
	case "file_too_large":
		return ErrFileTooLarge
	case "store_not_found":
		return ErrStoreNotFound
	case "store_suspended":
		return ErrStoreSuspended
	case "not_found":
		return ErrNotFound
	case "service_unavailable", "internal_server_error":
		return ErrServiceUnavailable
	case "rate_limited":
		return ErrRateLimited
	case "precondition_failed":
		return ErrPreconditionFailed
	default:
		return ErrUnknown
	}
}

// Each condition type below embeds *APIError, so Code, Message, StatusCode and RetryAfter are promoted
// Unwrap returns that base rather than the sentinel directly, which keeps a three-step chain: the typed error, the base, and the sentinel it maps to
// A caller can therefore branch with errors.As on the specific type, match any rejection with errors.As on *APIError, or test the condition with errors.Is

// NotFoundError reports a blob that does not exist
type NotFoundError struct {
	*APIError

	// URLOrPathname is the blob the operation addressed
	URLOrPathname string
}

// Unwrap returns the base error, which maps to ErrNotFound
func (e *NotFoundError) Unwrap() error { return e.APIError }

// AccessDeniedError reports invalid credentials or denied access
type AccessDeniedError struct {
	*APIError
}

// Unwrap returns the base error, which maps to ErrAccess
func (e *AccessDeniedError) Unwrap() error { return e.APIError }

// PreconditionFailedError reports an ETag mismatch on a conditional write or delete
type PreconditionFailedError struct {
	*APIError

	// IfMatch is the ETag the caller required
	IfMatch string
}

// Unwrap returns the base error, which maps to ErrPreconditionFailed
func (e *PreconditionFailedError) Unwrap() error { return e.APIError }

// RateLimitedError reports a request rejected for exceeding service limits
//
// RetryAfter is promoted from APIError and holds the delay the service asked for, when it sent one
type RateLimitedError struct {
	*APIError
}

// Unwrap returns the base error, which maps to ErrRateLimited
func (e *RateLimitedError) Unwrap() error { return e.APIError }

// ServiceUnavailableError reports a temporary service failure
type ServiceUnavailableError struct {
	*APIError
}

// Unwrap returns the base error, which maps to ErrServiceUnavailable
func (e *ServiceUnavailableError) Unwrap() error { return e.APIError }

// StoreError reports a store that is unknown or suspended
type StoreError struct {
	*APIError

	// StoreID is the store the client addressed, when it knows one
	StoreID string
}

// Unwrap returns the base error, which maps to ErrStoreNotFound or ErrStoreSuspended
func (e *StoreError) Unwrap() error { return e.APIError }

// ClientTokenError reports an upload that violated the policy of its client upload token
//
// Code, and the sentinel it maps to, separate expiry from a pathname mismatch, a rejected content type and an oversized body
type ClientTokenError struct {
	*APIError

	// Pathname is the upload the token was presented for
	Pathname string
}

// Unwrap returns the base error, which maps to the sentinel for the violated policy
func (e *ClientTokenError) Unwrap() error { return e.APIError }

// ValidationError reports input the client rejected before sending a request
type ValidationError struct {
	// Parameter names the argument or options field at fault, such as "pathname" or "PutOptions.IfMatch"
	Parameter string
	// Message describes the problem and already names Parameter
	Message string
}

// Error returns the message, which names the parameter at fault
func (e *ValidationError) Error() string {
	return e.Message
}

// Unwrap reports every rejected input as ErrInvalidInput
func (e *ValidationError) Unwrap() error {
	return ErrInvalidInput
}

// newValidationError builds the error returned for input rejected before a request is sent
func newValidationError(parameter string, message string) error {
	return &ValidationError{Parameter: parameter, Message: message}
}

// errorDetail carries the request-specific values a typed error reports
//
// It is read only when a request is rejected, so each call site fills in only the fields its operation has
type errorDetail struct {
	// target is the URL or pathname the operation addressed
	target string
	// ifMatch is the ETag a conditional write or delete required
	ifMatch string
	// storeID is the store the client addressed
	storeID string
}

// responseError preserves the service code and message without allowing an unbounded response body
func responseError(res *http.Response, detail errorDetail) error {
	// Read enough of the envelope to classify the failure
	body, readErr := io.ReadAll(io.LimitReader(res.Body, maximumErrorBodySize))

	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if readErr == nil {
		err := json.Unmarshal(body, &envelope)
		if err != nil {
			envelope.Error.Message = strings.TrimSpace(string(body))
		}
	}
	if envelope.Error.Code == "" {
		envelope.Error.Code = codeFromStatus(res.StatusCode)
	}

	// Retry-After is useful to callers implementing their own policy
	var retryAfter time.Duration
	retrySeconds, err := strconv.Atoi(res.Header.Get("Retry-After"))
	if err == nil && retrySeconds > 0 {
		retryAfter = time.Duration(retrySeconds) * time.Second
	}

	base := &APIError{
		Code:       envelope.Error.Code,
		Message:    envelope.Error.Message,
		StatusCode: res.StatusCode,
		RetryAfter: retryAfter,
	}

	rejection := typedError(base, detail)
	if readErr != nil {
		return fmt.Errorf("%w: read error response: %w", rejection, readErr)
	}
	return rejection
}

// typedError promotes a rejection to the most specific type that carries something beyond the base
func typedError(base *APIError, detail errorDetail) error {
	switch base.Code {
	case "not_found":
		return &NotFoundError{APIError: base, URLOrPathname: detail.target}
	case "forbidden":
		return &AccessDeniedError{APIError: base}
	case "precondition_failed":
		return &PreconditionFailedError{APIError: base, IfMatch: detail.ifMatch}
	case "rate_limited":
		return &RateLimitedError{APIError: base}
	case "service_unavailable", "internal_server_error":
		return &ServiceUnavailableError{APIError: base}
	case "store_not_found", "store_suspended":
		return &StoreError{APIError: base, StoreID: detail.storeID}
	case "content_type_not_allowed", "client_token_pathname_mismatch", "client_token_expired", "file_too_large":
		return &ClientTokenError{APIError: base, Pathname: detail.target}
	default:
		return base
	}
}

// codeFromStatus classifies useful HTTP failures even when a proxy strips the JSON envelope
func codeFromStatus(statusCode int) string {
	switch statusCode {
	case http.StatusForbidden, http.StatusUnauthorized:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusPreconditionFailed:
		return "precondition_failed"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	default:
		return "unknown_error"
	}
}
