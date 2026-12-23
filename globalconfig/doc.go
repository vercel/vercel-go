// Package globalconfig reads JSON values from Vercel Global Config.
//
// Create a [Client] once at startup and share it across goroutines. Pass the
// request context to each read. Reads normally use HTTP, including warm HTTP
// cache hits. On supported Vercel runtimes, an eligible native client created
// with [NewFromEnv] can use a local, usage-reported snapshot when the outermost
// handler is wrapped in functions.Handler and receives trusted platform request
// metadata. Without that integration, reads use HTTP. Do not rely on this
// integration where clients can forge platform metadata.
//
// Managed snapshots refresh in response to advertised versions, not on a fixed
// schedule. A cold miss and consistent reads use HTTP. Reporting failure before
// a lookup falls back to HTTP; a failure after a snapshot lookup preserves the
// result without retrying and disables the broken reporting connection. Socket
// writes do not prove downstream ingestion. See the README for freshness,
// failure behavior, and a plain handler example.
//
// [Client.Get] returns raw JSON, including a literal null. Use errors.Is with
// [ErrNotFound] to distinguish a missing key from a failed read, and decode
// successful results with encoding/json.Unmarshal.
package globalconfig
