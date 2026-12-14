// Package functions provides Vercel deployment metadata, request-header
// helpers, background work, and custom metrics, matching getEnv, geolocation,
// ipAddress, waitUntil, and metric in the JavaScript @vercel/functions package.
//
// Headers are explicit inputs, not ambient request state. WithHeaders carries a
// snapshot through a standard context.Context for downstream code.
//
// IPAddress and Geolocation read headers supplied by Vercel's proxy. They do not
// authenticate these values. Only trust them when your ingress prevents clients
// from supplying or overriding the proxy's headers.
//
// Wrap your server's handler with Handler, then call WaitUntil to keep a Vercel
// Function's invocation active while work continues after the response is sent.
// Deadline reports when Vercel will stop the invocation.
package functions
