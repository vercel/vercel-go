# TypeScript oracle fixtures

`oracle.json` records synthetic calls through the public `createClient` export from
[`vercel/storage` at `8b782e8051680dd933a73f35a5eae438e86f98e7`](https://github.com/vercel/storage/tree/8b782e8051680dd933a73f35a5eae438e86f98e7/packages/global-config).
The recorder replaces `fetch` before loading the SDK and refuses any origin other
than `example.test`; it never contacts a service. The token and all responses are
synthetic. It records methods, URL path and query, selected headers, response
status/headers/body, and public results. `undefined` becomes `missing`, SDK
identity and authorization are placeholders, and known SDK errors are mapped to
language-independent categories. JSON null remains an explicit value.

To compare or regenerate, use Node.js 22.18 or newer with native TypeScript
stripping, Git, and a clean checkout of `vercel/storage` at that exact commit.
The loader resolves the source's bundler-style imports and JSON metadata without
installing dependencies, building, copying the SDK, or editing that checkout:

```sh
cd globalconfig
STORAGE_CHECKOUT="$HOME/github.com/vercel/storage" sh testdata/record-oracle.sh --check
# After inspecting intentional recorder changes:
STORAGE_CHECKOUT="$HOME/github.com/vercel/storage" sh testdata/record-oracle.sh --write
```

`--check` is the default. The Go tests consume the checked-in fixture without
Node, the adjacent checkout, network access, or credentials. The external root
URL case records the oracle's `//item/...` path; its trailing slash is not
silently normalized by the recorder. Future Go behavior differences, including
safe key escaping and bounded stale-if-error, are tested and documented separately.
