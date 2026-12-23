# Managed snapshot verification

## Local benchmark

From `globalconfig/`, run:

```sh
go test -run '^$' -bench '^BenchmarkWarmGet$' -benchmem ./integration/benchmark
```

The benchmark seeds a synthetic snapshot and supplies simulated platform request metadata to a plain `functions.Handler`. A fake runtime drains and decodes real NUL-delimited IPC messages on a Unix socket; the comparison uses a real local HTTP server and an explicit HTTP-only client. The managed client's transport rejects and counts unexpected HTTP requests, so a regression cannot reach the public service. It times a single `Get` repeated inside one live invocation, after warming both paths, not handler setup or network propagation. Each run asserts one metric and zero HTTP requests per managed read, and one HTTP request and zero metrics per HTTP read. Timing includes concurrent IPC draining; neither local HTTP nor the peer represents production latency or ingestion.

## Optional authorized two-host check

This is a plan for a separately approved live run, not a deployment instruction or evidence that one has occurred. Use an isolated synthetic store and two Preview hosts: a plain Go HTTP container and a Go route through a framework host. Use the same local `globalconfig` and `functions` source revisions, including intended uncommitted changes, on both. Ensure the build actually resolves both local modules; the functions integration may require its own release before standalone module resolution works. Do not change production, authentication or protection settings. Obtain approval before deployments, store edits or cleanup; do not place credentials in source, build output or logs.

1. Create a shared probe using `NewFromEnv`, `functions.Handler` as the outermost handler, and the wrapped request context. Exercise `Get`, a missing `Get`, `Has`, a subset `GetAll` and `Digest`. Return only a known synthetic outcome label and boolean checks, with `Cache-Control: private, no-store`; never return values, raw digests, headers, upstream bodies, connection strings or credentials. Support a consistent-read control separately.
2. Configure a concurrency-safe counting `http.RoundTripper` around the real transport via `ClientOptions.HTTPClient`, counting both public API requests and `/embedded` refreshes separately. Keep process-local counts and take deltas across each stage, including background activity after the response. Run one probe at a time and allow background work to quiesce before sampling. Use an approved ephemeral means to compare whether the same process handled successive requests; record only the reused/not-reused result, not instance identifiers. HTTP counts alone do not prove a particular seed was embedded.
3. On each host record the first ordinary request, then repeated ordinary requests, then the consistent control. Record sanitized outcome labels, booleans, request counts by path class, and process reuse. The first request may use HTTP while a cold snapshot warms. Confirm a valid baseline before editing anything.
4. If specifically authorized, change only the isolated synthetic key once, without redeploying. Read ordinarily *before* using the consistent control, then observe bounded propagation with repeated ordinary reads on both hosts. Record labels, counts, elapsed time and whether the same process was reused. A restart is not evidence of warm invalidation; mixed results during propagation are not by themselves a failure. Then run the consistent control. Restore the original value if it still has the test value; stop rather than overwrite another writer's change. Verify restoration.
5. Report seeded startup, warm same-process invalidation and compatibility on each host as separate outcomes. Ask the owning runtime and accounting teams to verify usage acceptance and attribution through approved evidence; a 200, socket write, local fake peer or HTTP count cannot establish ingestion. Report blocked or unverified checks and any residual resources without private identifiers.
