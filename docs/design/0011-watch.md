# 0011. A Watch RPC that pushes changes

Status: Proposed

## Context

Clients learn about changes by polling. The Go client's `Resolver` asks every 5 seconds with an `ETag`, so an unchanged service costs a `304`, but a change still takes up to one interval to arrive, and every client polls on its own. 0005 and 0009 left a streaming watch for later, "once backends expose a change feed".

Neither backend has one. The memory backend could notify in process, but the PostgreSQL backend is shared by nodes that each see only their own writes. Expiry is no write at all: an instance becomes gone when its heartbeats stop, and cleanup removes it later, on whichever node runs first.

## Decision

- **Contract:** a server-streaming RPC on `RegistryService`:
  ```proto
  rpc Watch(WatchRequest) returns (stream WatchResponse);
  message WatchRequest  { string name = 1; }            // empty = every name
  message WatchResponse { bool snapshot = 1; repeated Instance added = 2; repeated string removed = 3; }
  ```
  The first message is a snapshot of every live instance (`snapshot = true`, all in `added`). Each later message lists what was added and removed since the message before, and is only sent when something changed. Heartbeats are not changes: an instance's name, address and port never change under one ID (0003).
- **Change feed by polling, on the server:** each node keeps one feed per watched name, shared by every stream that watches it. The feed lists the live instances through the discovery layer every `grpc.watch_interval` (default `1s`), diffs the result with the one before and sends the difference to each stream. Writes through the node (register, unregister, cleanup) wake the node's feeds at once. So a change through this node arrives at once, a change through another node within one interval, and an expiry within one interval of the TTL running out, cleanup or not. That is how lookups already define "live".
- **Cost:** one `List` per watched name per node per interval, whatever the number of streams, served by the lookup cache when it is on. Many clients watching one service cost what one does.
- **Back-pressure:** each stream has a buffer of 64 messages. A client that falls that far behind has its stream ended with `UNAVAILABLE`, reason `watch_too_slow`, instead of holding the feed back for everyone. Reconnecting gives it a fresh snapshot.
- **Storage failures:** a feed that cannot list keeps its streams open and tries again every interval. If it has not listed successfully for longer than `registry.service_ttl`, the streams end with `UNAVAILABLE`, reason `storage_unavailable`. A client then knows that its picture may be wrong, as the HTTP `Resolver` does with `ErrStale`.
- **Shutdown:** Beacon ends every stream with `UNAVAILABLE` before its graceful gRPC stop, so open watches do not hold shutdown up until `server.shutdown_timeout`.
- **Access:** `Watch` needs the `discover` permission and goes through the same access core (0010), in a stream interceptor. Ownership does not apply, as it does not to lookups.
- **Metrics:** streams are counted in `beacon_grpc_requests_total` when they end. Their duration is how long they were open.
- **HTTP and the Go client keep polling.** The Go client is HTTP-only (0009). A `Watch` over HTTP, as server-sent events, can follow if HTTP clients need it.

## Alternatives considered

- **PostgreSQL `LISTEN`/`NOTIFY`.** It pushes writes from every node at once, but not expiry, which is no write. Each node would still have to poll for expired instances, and also after a lost connection, when notifications sent meanwhile are gone. It would add a second, harder path that still needs this one underneath. If one interval of delay proves too slow, `NOTIFY` can be added later to wake feeds early, keeping polling as the source of truth.
- **A version column and "changes since" queries.** Removals leave no row to carry a version unless instances are deleted softly, which changes every query and cleanup. That is too much schema change for what a diff of a small list already gives.
- **Polling per stream.** It is simpler, but the cost grows with clients instead of with watched names.
- **Events with sequence numbers and resumption.** A reconnecting client gets a snapshot instead. Instances are few enough per name that a snapshot is cheap, and a snapshot cannot be resumed wrongly.

## Consequences

- Clients that hold a stream learn of changes through their node at once and of others within a second, without polling.
- Every node does a little work per watched name even when nothing changes. `grpc.watch_interval` trades that against delay.
- Long-lived streams need load balancers and proxies that allow them, and keepalives if they cut idle connections.

## Open questions

- An HTTP equivalent (server-sent events) for the Go client's `Resolver`. Default: not yet; the `Resolver` keeps polling with `ETag`.
