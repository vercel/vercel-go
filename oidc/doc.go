// Package oidc returns the Vercel OIDC token of the running workload, matching getVercelOidcToken in the JavaScript @vercel/oidc package
//
// GetTokenFromEnv reads the file VERCEL_OIDC_TOKEN_FILE points at when it is set, and VERCEL_OIDC_TOKEN otherwise. The platform replaces the token as it nears its expiry, so call GetTokenFromEnv whenever a token is needed instead of keeping its result
//
// GetTokenFromRequest returns the token in the x-vercel-oidc-token header of a request, and calls GetTokenFromEnv when the request has none
package oidc
