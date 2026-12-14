// Package oidc returns the Vercel OIDC token of the running workload, matching getVercelOidcToken in the JavaScript @vercel/oidc package
//
// GetToken reads the file VERCEL_OIDC_TOKEN_FILE points at when it is set, and VERCEL_OIDC_TOKEN otherwise. The platform replaces the token as it nears its expiry, so call GetToken whenever a token is needed instead of keeping its result
//
// ExchangeToken exchanges that token for one with another audience, for a service that expects a token issued for itself
package oidc
