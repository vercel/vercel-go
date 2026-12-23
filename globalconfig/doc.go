// Package globalconfig reads JSON values from Vercel Global Config over HTTP.
//
// Create a [Client] once at startup and share it across goroutines. Pass the
// request context to each read. Production reads contact the service even
// when the client has a cached response.
//
// [Client.Get] returns raw JSON, including a literal null. Use errors.Is with
// [ErrNotFound] to distinguish a missing key from a failed read, and decode
// successful results with encoding/json.Unmarshal.
package globalconfig
