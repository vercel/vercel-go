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
token, err := oidc.GetToken(ctx, nil)
if err != nil {
	return err
}

req.Header.Set("Authorization", "Bearer "+token)
```

`GetToken` needs no request and no configuration. It reads the token from:

1. The file `VERCEL_OIDC_TOKEN_FILE` points at, when that variable is set
2. `VERCEL_OIDC_TOKEN` otherwise

Vercel sets `VERCEL_OIDC_TOKEN_FILE` in a daemon, and `VERCEL_OIDC_TOKEN` in a build. `vercel env pull` writes `VERCEL_OIDC_TOKEN` for local development.

Vercel replaces the token in the file before it expires. Call `GetToken` each time you need a token, and don't keep the result in a variable or a client.

## In a Vercel Function

A Function receives its token in the `x-vercel-oidc-token` header of each request, and neither variable is set. Read the header first, and call `GetToken` when there is none, as in local development:

```go
token := r.Header.Get("X-Vercel-Oidc-Token")
if token == "" {
	var err error
	token, err = oidc.GetToken(r.Context(), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}
```

## Errors

- `oidc.ErrNoToken`: neither variable is set. Check that [OIDC federation](https://vercel.com/docs/oidc) is enabled for the project.
- An error wrapping `fs.ErrNotExist`: `VERCEL_OIDC_TOKEN_FILE` is set and the file isn't there. `GetToken` doesn't fall back to `VERCEL_OIDC_TOKEN` in that case.
- An error that the token expired. Locally, run `vercel env pull` again.
