# Vercel Queues for Go

Publish and consume messages with [Vercel Queues](https://vercel.com/docs/queues). This module requires Go 1.25 or later.

```sh
go get github.com/vercel/vercel-go/queue
```

## Publish messages

`queue.New(nil)` picks up Vercel credentials without requiring a token at startup. Use `SendJSON` for JSON, `SendBytes` or `SendStream` for an encoded payload, and `SendBatch` for up to 100 messages on one topic. Topic names contain only ASCII letters, digits, underscores, and hyphens. Batch results are in request order; check each result for failures even when the request succeeds.

```go
client, err := queue.New(nil)
if err != nil {
    return err
}
result, err := client.SendJSON(ctx, "orders-created", order, &queue.SendOptions{
    IdempotencyKey: order.ID,
    Delay:          10 * time.Second,
})
if err != nil {
    return err
}
// result.MessageID is empty if Queues accepted the message for deferred processing.
```

For the automatic client, an inbound Vercel callback's `X-Vercel-Oidc-Token` applies to outbound calls made with the handler's context. Otherwise the client reads the file named by `VERCEL_OIDC_TOKEN_FILE` for each request, or uses `VERCEL_OIDC_TOKEN` if no file is configured. During local `vercel dev`, the client uses the broker configured by `VERCEL_QUEUE_BASE_URL` and `VERCEL_QUEUE_TOKEN` when there is no deployed environment. Use `NewFromRequest` to bind a trusted Vercel request's token to a separate client (or use normal credential discovery if the header is absent), or `NewFromToken` to bind an explicit token.

The default region comes from `VERCEL_REGION`, with `iad1` as the fallback. By default, the client uses `VERCEL_DEPLOYMENT_ID` when available and leaves routing headers unset. Queues uses deployment-pinned routing for both push and pull delivery. Set `ClientOptions.DeploymentID` to target a specific deployment, or `DeploymentUnpinned` to omit the deployment ID.

Set `ClientOptions.Routing` to `RoutingPin` to explicitly request pinned routing. `RoutingFollow` opts in to following the active deployment. It requires a deployment ID and a project with Track queues enabled, and supports pull delivery only.

## Run a push subscriber

Use `ListenAndServe` for a Vercel container subscriber. It listens on `$PORT` (or `:8080`) and accepts callbacks on any path. Use `HTTPHandler` to mount the same behavior on an existing HTTP server. Keep this handler behind trusted Vercel subscriber ingress; it does not authenticate arbitrary public requests.

```go
ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
defer stop()

client, err := queue.New(nil)
if err != nil {
    log.Fatal(err)
}
mux := queue.NewServeMux()
mux.HandleFunc("orders-created", handleOrder)
mux.HandleFunc("orders-*", handleOtherOrders)
if err := client.ListenAndServe(ctx, mux, nil); err != nil {
    log.Fatal(err)
}
```

The router prefers exact matches, then the longest matching wildcard prefix. Use `msg.Unmarshal(&value)` to decode a JSON payload, or read `msg.Body` for raw bytes. Delivery is at least once: make handlers safe to run more than once.

While a handler runs, the SDK renews the message lease. Return `nil` to acknowledge the message, `queue.RetryAfter(delay, err)` to reschedule it, or another error to leave it unacknowledged. Canceling the listener context stops it accepting new connections and lets active handlers finish within `ShutdownTimeout`.

## Run a pull worker

Provide an explicit `ClientOptions.Region` and a `PollOptions.ConsumerGroup`. Use the same region as the producer. A `ServeMux` supplies the topics if it registers only concrete names. If any pattern has a wildcard, or you aren't using a `ServeMux`, set `PollOptions.Topics` explicitly. When using a `ServeMux`, each explicit topic must match a registered route.

```go
client, err := queue.New(&queue.ClientOptions{Region: "iad1"})
if err != nil {
    return err
}
return client.Poll(ctx, mux, &queue.PollOptions{
    ConsumerGroup: "billing-workers",
    Topics:        []string{"orders-created", "orders-updated"},
    Concurrency:   4,
    BatchSize:     4,
    OnError:       func(err error) { log.Print(err) },
})
```

`Poll` renews leases and settles messages like `ListenAndServe`. Canceling its context stops polling and cancels active handler contexts. After a handler returns, `Poll` gives its settlement up to 30 seconds to finish. Use `Receive` or `ReceiveByID` when you need direct control. Low-level deliveries buffer the body and do not renew automatically. Call `Delivery.Ack` to acknowledge the message or `Delivery.ChangeVisibility` to update the remaining lease. `Delivery.Close` does not acknowledge it.

Use `errors.Is` to check for conditions such as `queue.ErrRateLimited` or `queue.ErrMessageLocked`. Use `errors.As` to get a `*queue.APIError` or `*queue.ValidationError` for details.
