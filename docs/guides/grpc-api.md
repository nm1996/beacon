# gRPC API

The gRPC API that runs alongside HTTP.

Setting `grpc.port` serves the same registry over gRPC, for generated clients in any language. The contract is [`api/beacon/v1/registry.proto`](../../api/beacon/v1/registry.proto), and the generated Go code is in the same directory, importable as `github.com/nm1996/beacon/api/beacon/v1`.

```toml
[grpc]
port = 9090
```

```go
conn, err := grpc.NewClient("beacon:9090", grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{})))
registry := beaconv1.NewRegistryServiceClient(conn)

ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
registered, err := registry.Register(ctx, &beaconv1.RegisterRequest{Name: "orders", Address: "10.0.0.12", Port: 8081})
```

- `Register`, `Heartbeat`, `Unregister` and `ListInstances` behave as the HTTP endpoints do, including `id`, `idempotency_key` (the HTTP API's `Idempotency-Key`) and paging, here with `page_size` and `page_token`.
- The listener uses the same TLS settings, and the same authentication: an `authorization: Bearer <token>` metadata entry, or a client certificate. Permissions, ownership and quotas apply the same way.
- The rate limits are the HTTP API's own limiters, so a client has one budget across both transports. A gRPC peer is keyed by its connection's address; `server.trusted_proxies` does not apply.
- Errors use the standard status codes and carry a `google.rpc.ErrorInfo` with domain `beacon` and, as `reason`, the HTTP API's error code, such as `instance_not_owned`:

  | Code | Situation |
  |---|---|
  | `InvalidArgument` | Invalid input, or a reused idempotency key |
  | `NotFound` | Unknown instance |
  | `PermissionDenied` | Another caller's instance, or a missing permission |
  | `AlreadyExists` | The `id` is another instance's |
  | `ResourceExhausted` | Quotas, and rate limits, which also carry `google.rpc.RetryInfo` |
  | `Unauthenticated` | Missing or unknown credentials |
  | `Unavailable` | A `Watch` stream that Beacon ended; reconnect |

- `Watch` streams changes instead of polling; see below.
- The standard `grpc.health.v1` health service and server reflection are served without credentials, so `grpc_health_probe` and `grpcurl` work.
- `mise run proto` regenerates the Go code after changing the `.proto`, and CI fails if the committed code is out of date.

## Watching for changes

`Watch` keeps a stream open and sends the live instances of one name, or of every name when `name` is empty, followed by every change. It needs the `discover` permission.

```go
stream, err := registry.Watch(ctx, &beaconv1.WatchRequest{Name: "payments"})
if err != nil {
	return err
}

instances := map[string]*beaconv1.Instance{}

for {
	message, err := stream.Recv()
	if err != nil {
		return err // reconnect after a short wait; see below
	}

	if message.GetSnapshot() {
		clear(instances)
	}

	for _, id := range message.GetRemoved() {
		delete(instances, id)
	}

	for _, instance := range message.GetAdded() {
		instances[instance.GetId()] = instance
	}
}
```

- The first message has `snapshot` set and lists every live instance in `added`. Each later message lists what was `added` and `removed` since the one before, and is only sent when something changed. Apply `removed` before `added`: an instance whose address or port changed under the same ID appears in both.
- Heartbeats are not changes, so `last_heartbeat` is only as fresh as the message that carried the instance.
- Changes made through the node you are connected to arrive at once. Changes made through other nodes, and instances that expire, arrive within `grpc.watch_interval` (default `1s`). Each node lists the instances of a watched name once per interval, however many streams watch it.
- Beacon ends a stream with `UNAVAILABLE` and one of these reasons, after which a new `Watch` starts with a fresh snapshot:
  - `shutting_down`: the node is stopping.
  - `watch_too_slow`: the client fell 64 messages behind.
  - `storage_unavailable`: the node could not read its storage for longer than `registry.service_ttl`. Shorter outages keep the stream open and send nothing meanwhile.
- Streams are counted in `beacon_grpc_requests_total` when they end, and `beacon_grpc_request_duration_seconds` records how long they were open.
- Load balancers and proxies in front of the gRPC port must allow long-lived streams. If one cuts idle connections, set client keepalives shorter than its idle timeout.

The Go client in `client` uses the HTTP API, whose `Resolver` keeps polling with `ETag`. Use the generated gRPC client for `Watch`.
