// Package safehttp provides an HTTP client for requests to ordinary public
// unicast origins.
//
// The client applies an egress policy before any network operation: it accepts
// only absolute HTTP and HTTPS URLs, validates the authority and port, resolves
// DNS under the request context, and rejects addresses that are not ordinary
// public unicast. Redirects are revalidated at every hop. Only Accept,
// Content-Type, User-Agent, and a policy-approved Authorization header are
// forwarded; cookies, Referer, proxy metadata, and custom headers are dropped.
// Request and response framing is left to net/http, response bodies stream to
// the caller under a byte limit applied after transparent decompression, and
// TLS uses the system trust store.
//
// The client is not a complete egress security boundary. It validates URLs and
// destinations, but the application still owns and authorizes the request
// method, headers, body, replay callback, context, and configuration, and is
// responsible for choosing the initial recipient. Never forward an inbound
// request or its headers wholesale. Public reachability does not make a
// destination trustworthy; pair this package with application-level
// authorization and egress controls where those are required. AllowedHosts is
// a destination filter, not a statement of ownership: DNS suffixes grant
// access to every matching name and say nothing about who operates them. DNS
// answers can change after a check, so deployments should also filter egress
// at the network layer. Services must tolerate safehttp dropping headers,
// enforcing limits, and narrowing destinations rather than weakening their
// configuration.
//
// Response bodies stream; callers must check read errors before using partial
// data and must close every returned response body, including non-2xx and
// unfollowed redirect responses. Errors wrap the package sentinels or the
// underlying DNS, TLS, timeout, cancellation, and I/O errors, so inspect them
// with errors.Is and errors.As. Errors can include URLs and network details;
// redact diagnostics and return uniform errors to untrusted callers.
package safehttp
