// Package functions provides Vercel deployment metadata and request-header
// helpers, matching GetEnv, Geolocation, and IPAddress in the JavaScript
// @vercel/functions package.
//
// Headers are explicit inputs, not ambient request state. WithHeaders carries a
// snapshot through a standard context.Context for downstream code.
//
// IPAddress and Geolocation read headers supplied by Vercel's proxy. They do not
// authenticate these values. Only trust them when your ingress prevents clients
// from supplying or overriding the proxy's headers.
package functions
