# Vercel OIDC for Go

`github.com/vercel/vercel-go/oidc` returns the [Vercel OIDC token](https://vercel.com/docs/oidc) of the running workload.  
Send it to AWS, Google Cloud, Azure, or your own API to authenticate without storing a long-lived secret.  
It's the Go counterpart of `getVercelOidcToken` in the JavaScript [`@vercel/oidc`](https://vercel.com/docs/oidc/reference) package.

See the [reference on pkg.go.dev](https://pkg.go.dev/github.com/vercel/vercel-go/oidc) for the full API documentation.

## Install

```sh
go get github.com/vercel/vercel-go/oidc
```

The package requires Go 1.25 or newer.

```go
import "github.com/vercel/vercel-go/oidc"
```

## Get the token

```go
token, err := oidc.GetTokenFromEnv(ctx, nil)
if err != nil {
	return err
}

req.Header.Set("Authorization", "Bearer "+token)
```

`GetTokenFromEnv` reads the token from the environment:

1. The file that `VERCEL_OIDC_TOKEN_FILE` points to, when that variable is set
2. `VERCEL_OIDC_TOKEN` otherwise

Vercel sets the right one for you when your code runs on Vercel.

A token is short-lived, so call `GetTokenFromEnv` each time you need one, and don't keep the result in a variable or a client.

## In local development

- **With `vercel dev`**, the Vercel CLI sets `VERCEL_OIDC_TOKEN` for you.
- **With your own command**, such as `go run .`, run `vercel env pull` to write `VERCEL_OIDC_TOKEN` to `.env.local`, then load that file into your environment. The development token expires after 12 hours, so pull again when it does.

## In a Vercel Function

A Vercel Function also receives its token in the `x-vercel-oidc-token` header of each request. `GetTokenFromRequest` returns that token, and calls `GetTokenFromEnv` when the request has none:

```go
func handler(w http.ResponseWriter, r *http.Request) {
	token, err := oidc.GetTokenFromRequest(r, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Send the token to the service you call
}
```

Call it in every request, because each request carries its own token.

## Errors

`GetTokenFromEnv` and `GetTokenFromRequest` return the same errors:

- `oidc.ErrNoToken`: there is no token. Neither variable is set and, for `GetTokenFromRequest`, the request has no `x-vercel-oidc-token` header. On Vercel, check that [OIDC federation](https://vercel.com/docs/oidc) is enabled for the project. Locally, see [In local development](#in-local-development).
- An error wrapping `fs.ErrNotExist`: `VERCEL_OIDC_TOKEN_FILE` is set, but the file doesn't exist. Neither function falls back to `VERCEL_OIDC_TOKEN` in that case.
- An error that the token expired. The message says where the token came from. Neither function falls back to another token in that case. In local development, the token expires after 12 hours, so run `vercel env pull` to get a new one.
