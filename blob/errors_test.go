package blob

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAPIErrorUnwrapClassifiesEveryServiceCode(t *testing.T) {
	tests := []struct {
		code   string
		target error
	}{
		{code: "forbidden", target: ErrAccess},
		{code: "content_type_not_allowed", target: ErrContentTypeNotAllowed},
		{code: "client_token_pathname_mismatch", target: ErrPathnameMismatch},
		{code: "client_token_expired", target: ErrClientTokenExpired},
		{code: "file_too_large", target: ErrFileTooLarge},
		{code: "store_not_found", target: ErrStoreNotFound},
		{code: "store_suspended", target: ErrStoreSuspended},
		{code: "not_found", target: ErrNotFound},
		{code: "service_unavailable", target: ErrServiceUnavailable},
		{code: "internal_server_error", target: ErrServiceUnavailable},
		{code: "rate_limited", target: ErrRateLimited},
		{code: "precondition_failed", target: ErrPreconditionFailed},
		{code: "unrecognized", target: ErrUnknown},
		{code: "", target: ErrUnknown},
	}

	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			// Verify the stable errors.Is contract for every service code
			err := &APIError{Code: test.code}

			require.ErrorIs(t, err, test.target)
		})
	}
}

func TestAPIErrorFormatsServiceMessages(t *testing.T) {
	tests := []struct {
		name     string
		err      *APIError
		expected string
	}{
		{name: "code and trimmed message", err: &APIError{Code: "rate_limited", Message: "  slow down  "}, expected: "rate_limited: slow down"},
		{name: "message without code", err: &APIError{Message: "plain failure"}, expected: "plain failure"},
		{name: "status fallback", err: &APIError{Code: "not_found", StatusCode: http.StatusNotFound}, expected: "not_found: Not Found"},
		{name: "unknown status with code", err: &APIError{Code: "unknown_error", StatusCode: 999}, expected: "unknown_error"},
		{name: "unknown status without code", err: &APIError{StatusCode: 999}, expected: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Format the most useful available service context
			require.Equal(t, test.expected, test.err.Error())
		})
	}
}

func TestCodeFromStatusClassifiesFallbacks(t *testing.T) {
	tests := []struct {
		statusCode int
		expected   string
	}{
		{statusCode: http.StatusUnauthorized, expected: "forbidden"},
		{statusCode: http.StatusForbidden, expected: "forbidden"},
		{statusCode: http.StatusNotFound, expected: "not_found"},
		{statusCode: http.StatusPreconditionFailed, expected: "precondition_failed"},
		{statusCode: http.StatusTooManyRequests, expected: "rate_limited"},
		{statusCode: http.StatusServiceUnavailable, expected: "service_unavailable"},
		{statusCode: http.StatusBadGateway, expected: "unknown_error"},
	}

	for _, test := range tests {
		t.Run(http.StatusText(test.statusCode), func(t *testing.T) {
			// Classify errors even when no service envelope is available
			require.Equal(t, test.expected, codeFromStatus(test.statusCode))
		})
	}
}

func TestResponseErrorParsesEnvelopeAndFallbacks(t *testing.T) {
	tests := []struct {
		name          string
		statusCode    int
		body          string
		retryAfter    string
		expectedCode  string
		expectedMsg   string
		expectedRetry time.Duration
		expectedError error
	}{
		{
			name:          "JSON envelope",
			statusCode:    http.StatusTooManyRequests,
			body:          `{"error":{"code":"rate_limited","message":"slow down"}}`,
			retryAfter:    "12",
			expectedCode:  "rate_limited",
			expectedMsg:   "slow down",
			expectedRetry: 12 * time.Second,
			expectedError: ErrRateLimited,
		},
		{
			name:          "explicit code overrides status",
			statusCode:    http.StatusTooManyRequests,
			body:          `{"error":{"code":"store_suspended","message":"disabled"}}`,
			retryAfter:    "invalid",
			expectedCode:  "store_suspended",
			expectedMsg:   "disabled",
			expectedError: ErrStoreSuspended,
		},
		{
			name:          "plain text response",
			statusCode:    http.StatusServiceUnavailable,
			body:          "  temporarily unavailable  ",
			retryAfter:    "0",
			expectedCode:  "service_unavailable",
			expectedMsg:   "temporarily unavailable",
			expectedError: ErrServiceUnavailable,
		},
		{
			name:          "empty response",
			statusCode:    http.StatusNotFound,
			body:          "",
			retryAfter:    "-1",
			expectedCode:  "not_found",
			expectedMsg:   "",
			expectedError: ErrNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Decode the response through the same bounded error path used by the client
			headers := http.Header{"Retry-After": []string{test.retryAfter}}
			res := mockResponse(test.statusCode, test.body, headers)
			err := responseError(res, errorDetail{})
			closeErr := res.Body.Close()
			require.NoError(t, closeErr)

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			require.ErrorIs(t, err, test.expectedError)
			require.Equal(t, test.expectedCode, apiErr.Code)
			require.Equal(t, test.expectedMsg, apiErr.Message)
			require.Equal(t, test.statusCode, apiErr.StatusCode)
			require.Equal(t, test.expectedRetry, apiErr.RetryAfter)
		})
	}
}

func TestResponseErrorBoundsAndPreservesReadFailures(t *testing.T) {
	t.Run("bounded body", func(t *testing.T) {
		// Prevent an untrusted error response from growing without limit
		body := strings.Repeat("x", maximumErrorBodySize+1024)
		res := mockResponse(http.StatusBadGateway, body, nil)
		err := responseError(res, errorDetail{})
		closeErr := res.Body.Close()
		require.NoError(t, closeErr)

		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Len(t, apiErr.Message, maximumErrorBodySize)
		require.ErrorIs(t, err, ErrUnknown)
	})

	t.Run("body read failure", func(t *testing.T) {
		// Preserve reader failures for callers that need to classify transport problems
		readErr := errors.New("read failed")
		body := &trackingReadCloser{reader: &partialErrorReader{err: readErr}}
		res := responseWithBody(http.StatusBadGateway, body)
		err := responseError(res, errorDetail{})
		closeErr := res.Body.Close()
		require.NoError(t, closeErr)

		require.ErrorIs(t, err, readErr)
	})
}

// classifyResponse turns a mock response into an error and closes its body, which is what the client does with a real one
func classifyResponse(t *testing.T, statusCode int, body string, headers http.Header, detail errorDetail) error {
	t.Helper()

	res := mockResponse(statusCode, body, headers)
	err := responseError(res, detail)
	closeErr := res.Body.Close()
	require.NoError(t, closeErr)

	return err
}

func TestResponseErrorPromotesConditionsToTypedErrors(t *testing.T) {
	// Every typed error stays reachable as *APIError and as its sentinel, and carries the detail its condition has
	detail := errorDetail{target: "images/a.png", ifMatch: `"etag-1"`, storeID: "storeid"}

	t.Run("not found", func(t *testing.T) {
		err := classifyResponse(t, http.StatusNotFound, `{"error":{"code":"not_found","message":"missing"}}`, nil, detail)

		var notFoundErr *NotFoundError
		require.ErrorAs(t, err, &notFoundErr)
		require.Equal(t, "images/a.png", notFoundErr.URLOrPathname)
		require.ErrorIs(t, err, ErrNotFound)

		// The base error remains reachable through the typed one
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
		require.Equal(t, "not_found: missing", err.Error())
	})

	t.Run("precondition failed", func(t *testing.T) {
		err := classifyResponse(t, http.StatusPreconditionFailed, `{"error":{"code":"precondition_failed"}}`, nil, detail)

		var preconditionErr *PreconditionFailedError
		require.ErrorAs(t, err, &preconditionErr)
		require.Equal(t, `"etag-1"`, preconditionErr.IfMatch)
		require.ErrorIs(t, err, ErrPreconditionFailed)
	})

	t.Run("access denied", func(t *testing.T) {
		err := classifyResponse(t, http.StatusForbidden, `{"error":{"code":"forbidden"}}`, nil, detail)

		var accessErr *AccessDeniedError
		require.ErrorAs(t, err, &accessErr)
		require.ErrorIs(t, err, ErrAccess)
	})

	t.Run("rate limited", func(t *testing.T) {
		headers := http.Header{"Retry-After": []string{"30"}}
		err := classifyResponse(t, http.StatusTooManyRequests, `{"error":{"code":"rate_limited"}}`, headers, detail)

		var rateLimitedErr *RateLimitedError
		require.ErrorAs(t, err, &rateLimitedErr)
		require.Equal(t, 30*time.Second, rateLimitedErr.RetryAfter)
		require.ErrorIs(t, err, ErrRateLimited)
	})

	t.Run("service unavailable", func(t *testing.T) {
		err := classifyResponse(t, http.StatusInternalServerError, `{"error":{"code":"internal_server_error"}}`, nil, detail)

		var unavailableErr *ServiceUnavailableError
		require.ErrorAs(t, err, &unavailableErr)
		require.ErrorIs(t, err, ErrServiceUnavailable)
	})

	t.Run("store", func(t *testing.T) {
		// One type covers both store conditions, which the code and the sentinel still separate
		stores := map[string]error{"store_not_found": ErrStoreNotFound, "store_suspended": ErrStoreSuspended}
		for code, sentinel := range stores {
			err := classifyResponse(t, http.StatusBadRequest, `{"error":{"code":"`+code+`"}}`, nil, detail)

			var storeErr *StoreError
			require.ErrorAs(t, err, &storeErr)
			require.Equal(t, "storeid", storeErr.StoreID)
			require.Equal(t, code, storeErr.Code)
			require.ErrorIs(t, err, sentinel)
		}
	})

	t.Run("client token policy", func(t *testing.T) {
		// One type covers every client token violation, which the code and the sentinel still separate
		violations := map[string]error{
			"content_type_not_allowed":       ErrContentTypeNotAllowed,
			"client_token_pathname_mismatch": ErrPathnameMismatch,
			"client_token_expired":           ErrClientTokenExpired,
			"file_too_large":                 ErrFileTooLarge,
		}
		for code, sentinel := range violations {
			err := classifyResponse(t, http.StatusBadRequest, `{"error":{"code":"`+code+`"}}`, nil, detail)

			var tokenErr *ClientTokenError
			require.ErrorAs(t, err, &tokenErr)
			require.Equal(t, "images/a.png", tokenErr.Pathname)
			require.Equal(t, code, tokenErr.Code)
			require.ErrorIs(t, err, sentinel)
		}
	})

	t.Run("unclassified", func(t *testing.T) {
		// A code with nothing extra to report stays the base error
		err := classifyResponse(t, http.StatusBadRequest, `{"error":{"code":"something_else","message":"nope"}}`, nil, detail)

		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, apiErr, err)
		require.ErrorIs(t, err, ErrUnknown)
	})
}

func TestValidationErrorNamesTheParameterAtFault(t *testing.T) {
	// Input rejected before a request names the options field or argument, and matches one sentinel
	err := newValidationError("PutOptions.IfMatch", "IfMatch requires AllowOverwrite set to OverwriteAllow")

	var validationErr *ValidationError
	require.ErrorAs(t, err, &validationErr)
	require.Equal(t, "PutOptions.IfMatch", validationErr.Parameter)
	require.Equal(t, "IfMatch requires AllowOverwrite set to OverwriteAllow", err.Error())
	require.ErrorIs(t, err, ErrInvalidInput)

	// A rejected input is never mistaken for a service rejection
	var apiErr *APIError
	require.NotErrorAs(t, err, &apiErr)
}
