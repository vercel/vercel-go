# Vercel OIDC test app

This is a small Blob-backed HTTP API that runs on Vercel and authenticates with the platform OIDC credential instead of a read-write token. Continuous integration deploys nothing itself: Vercel builds this directory on every push, and the workflow then waits for that deployment and runs `-tags oidc_test` against it. A successful run proves that `vercel-go/blob` works with a short-lived `VERCEL_OIDC_TOKEN` and a separately configured store.

The app creates a client with `NewFromRequest` for every request, which is the default the package README recommends for every application. A client per request is not a nicety here: Vercel exposes `VERCEL_OIDC_TOKEN` to builds and local runs, but a deployed function only ever sees its credential on the `x-vercel-oidc-token` request header, and `NewFromRequest` reads it from the request it is given.

```go
client, err := blob.NewFromRequest(r, os.Getenv("BLOB_PRIVATE_STORE_ID"), &blob.ClientOptions{
	Access: blob.AccessPrivate,
})
```

Every operation runs against that store with `AccessPrivate`, which is fixed rather than configurable.

## Endpoints

| Method | Path | Behavior |
| ---- | ---- | ---- |
| `GET` | `/health` | Reports the store, where its OIDC credential came from, and the commit |
| `POST` | `/object/:id` | Writes the request body and returns the blob metadata as JSON |
| `GET` | `/object/:id` | Returns the stored bytes |
| `DELETE` | `/object/:id` | Removes the object |

`GET /health` never touches the store, so it answers even when the deployment is misconfigured. That is what makes a failing test tell configuration apart from a client bug, and its `commit` field is how the workflow confirms it is testing the deployment built from the commit under test.

Objects live under the `vercel-go/blob-oidc/` prefix, an id must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`, and a request body larger than 1MB is rejected. Together these keep the endpoints from writing anywhere else in the store.

## Reaching it

The app authenticates nobody. Vercel Deployment Protection guards it instead, and [Trusted Sources](https://vercel.com/docs/deployment-protection/methods-to-bypass-deployment-protection/trusted-sources) admits this repository's workflow runs while everyone else keeps getting the protection challenge. Every request from the workflow carries the OIDC token GitHub issued to that run:

```
x-vercel-trusted-oidc-idp-token: <github actions oidc token>
```

Vercel verifies the signature against GitHub's published keys and matches the claims configured on the project before the request reaches the function, so the app itself never sees an unauthorized caller and holds no verification code of its own.

## Deploying it

Create a Vercel project from this repository with:

- **Root Directory**: `testing/vercel`
- **Include source files outside of the Root Directory in the Build Step**: enabled
- **Framework Preset**: Go

Then configure the project:

- Connect the private Vercel Blob store the tests should write to
- Enable [OIDC federation](https://vercel.com/docs/oidc) so Vercel injects `VERCEL_OIDC_TOKEN` into the deployment
- Set `BLOB_PRIVATE_STORE_ID` to that store's identifier, because an OIDC token does not embed one. The app always uses private access, so the store has to be a private one
- Under **Deployment Protection** > **Trusted Sources** > **External Services**, add **GitHub Actions** for this repository and allow it to reach the environments the workflow tests

Leave Deployment Protection on. The trusted source rule is what lets the workflow through it, and nothing else gets in.

## Wiring up continuous integration

On the GitHub repository:

- Set the `VERCEL_OIDC_APP_ENABLED` variable to `true`. Until it is, the workflow skips the deployment wait and the OIDC tests, so the rest of continuous integration keeps passing while this project is being set up.
- Nothing else. The workflow mints its own OIDC token with `id-token: write`, so there is no secret to store. If the trusted source rule does not match, the deployment answers with a protection challenge and the workflow says so rather than reporting a confusing test failure.
- Optionally set the `VERCEL_OIDC_APP_URL` variable to pin one URL. The workflow otherwise reads the deployment URL for the exact commit from its GitHub deployment statuses, because the URL Vercel generates for a commit embeds a random hash rather than the commit SHA.

## Running it locally

`vercel env pull` writes a short-lived `VERCEL_OIDC_TOKEN` into `.env.local`, which is the fallback a local run uses because it has no request header to read:

```
BLOB_PRIVATE_STORE_ID=... VERCEL_OIDC_TOKEN=... PORT=3000 go run .
```

The tests accept any base URL, so they can be pointed at that process:

```
VERCEL_APP_URL=http://127.0.0.1:3000 go test -race -tags oidc_test -run TestOIDC ../..
```

A local process has no Deployment Protection in front of it, so the tests need no token. The one that checks an untrusted caller is turned away skips itself when `GITHUB_OIDC_TOKEN` is unset.
