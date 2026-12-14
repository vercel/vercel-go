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

`GetToken` reads the token from the environment:

1. The file that `VERCEL_OIDC_TOKEN_FILE` points to, when that variable is set
2. `VERCEL_OIDC_TOKEN` otherwise

Vercel sets the right one for you when your code runs on Vercel.

A token is short-lived, so call `GetToken` each time you need one, and don't keep the result in a variable or a client.

## Get a token for another audience

The audience of the token, its `aud` claim, is `https://vercel.com/<team>`. When a service expects a different audience, exchange the token for one that has it:

```go
token, err := oidc.GetToken(ctx, nil)
if err != nil {
	return err
}

exchanged, err := oidc.ExchangeToken(ctx, token, "https://api.example.com", nil)
if err != nil {
	return err
}

req.Header.Set("Authorization", "Bearer "+exchanged.Token)
```

The new token identifies the same workload. Its issuer is always `https://oidc.vercel.com/<team>`, even when the project uses the global issuer.

`ExchangeToken` sends a request to Vercel on every call. Keep the result and use it until `exchanged.ExpiresAt`, then exchange the current token again.

It's the Go counterpart of `exchangeVercelOidcToken` in `@vercel/oidc`.

## In local development

- **With `vercel dev`**, the Vercel CLI sets `VERCEL_OIDC_TOKEN` for you.
- **With your own command**, such as `go run .`, run `vercel env pull` to write `VERCEL_OIDC_TOKEN` to `.env.local`, then load that file into your environment. The development token expires after 12 hours, so pull again when it does.

## In a Vercel Function

A Vercel Function also receives its token in the `x-vercel-oidc-token` header of each request. You can read the header first, and call `GetToken` when there is none:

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

- `oidc.ErrNoToken`: neither variable is set. On Vercel, check that [OIDC federation](https://vercel.com/docs/oidc) is enabled for the project. Locally, see [In local development](#in-local-development).
- An error wrapping `fs.ErrNotExist`: `VERCEL_OIDC_TOKEN_FILE` is set, but the file doesn't exist. `GetToken` doesn't fall back to `VERCEL_OIDC_TOKEN` in that case.
- An error that the token expired. Locally, run `vercel env pull` again.
