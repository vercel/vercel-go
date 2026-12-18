// Package oidc returns the Vercel OIDC token of the running workload, matching getVercelOidcToken in the JavaScript @vercel/oidc package
//
// GetToken reads the file VERCEL_OIDC_TOKEN_FILE points at when it is set, and VERCEL_OIDC_TOKEN otherwise. When neither is set or VERCEL_OIDC_TOKEN has expired in a linked local project (.vercel/project.json), GetToken refreshes the token through the Vercel CLI and caches it on disk. The platform replaces the token as it nears its expiry, so call GetToken whenever a token is needed instead of keeping its result
package oidc
