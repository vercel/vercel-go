// Package blob provides a server-side client for Vercel Blob
//
// The client supports buffered and streaming transfers, multipart uploads, metadata, listing, copying, deletion, folders, and scoped client upload URLs
// Each authentication type has its own constructor: NewFromRequest reads the OIDC token of an incoming request, NewFromToken takes a read-write token, NewFromTokenSource resolves a token for every request, and NewFromEnv reads the environment
// NewFromRequest is the one to start with, because the same code works on Vercel, where the token arrives on the request, and off it, where the client falls back to VERCEL_OIDC_TOKEN
// NewFromEnv suits code with no incoming request, which mostly means a build container, and prefers the Vercel OIDC credential in VERCEL_OIDC_TOKEN, or in the file VERCEL_OIDC_TOKEN_FILE points at, next to a store ID in BLOB_STORE_ID over a read-write token in BLOB_READ_WRITE_TOKEN
// Signing needs a read-write token, so a client authenticating with an OIDC credential cannot sign rather than falling back to a read-write token the environment happens to carry
// NewFromEnv rejects a BLOB_READ_WRITE_TOKEN naming a store other than BLOB_STORE_ID, and no client signs with a read-write token for a store other than the one it addresses
package blob
