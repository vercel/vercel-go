package functions

import (
	"context"
	"net/http"
)

type headersKey struct{}

// WithHeaders returns a child of parent containing a copy of headers.
// Later changes to headers do not affect the stored snapshot. The child retains
// the parent's cancellation, deadline, and values. As with context.WithValue,
// parent must not be nil.
func WithHeaders(parent context.Context, headers http.Header) context.Context {
	return context.WithValue(parent, headersKey{}, headers.Clone())
}

// Headers returns a copy of the headers stored by WithHeaders, or nil if none
// were stored. Changes to the returned map do not affect subsequent calls.
// ctx must not be nil.
func Headers(ctx context.Context) http.Header {
	headers, _ := ctx.Value(headersKey{}).(http.Header)
	return headers.Clone()
}
