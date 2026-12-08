# 0010. One access core for HTTP and gRPC

Status: Proposed

## Context

0009 left the gRPC interceptor mirroring the HTTP Guard instead of sharing it: each transport reads credentials, reserves a place under the failed-authentication limit, identifies the caller, checks the permission and reports the failure on its own. The copies have already drifted:

- HTTP accepts the `Bearer` scheme in any letter case, as RFC 9110 requires; gRPC only accepts `Bearer ` exactly.
- HTTP reads the first `Authorization` header and ignores the rest; gRPC refuses more than one `authorization` value.
- HTTP logs every refused request, with the reason and, for an unlisted certificate, its names; gRPC logs nothing, so an operator sees gRPC failures only in `beacon_auth_failures_total`.
- HTTP tells a client which part of its credentials is wrong; gRPC answers every unauthenticated call with one message.

A streaming `Watch` RPC needs the same checks again, in a stream interceptor, which would make a third copy.

## Decision

- A new package, `internal/access`, holds the one implementation. Its `Gate` takes the call's credentials (every `authorization` value, the verified client certificate, the client network) and the permission the call needs, and returns either the caller or a `Refusal`.
- The `Gate` does everything that does not depend on the transport: the failed-authentication reservation and its spend or release, parsing `Bearer <token>`, authenticating the token or the certificate, the permission check, the `AuthFailed` and `RateLimited` callbacks, and the log line of every refusal. Requests without credentials are logged at debug level, as HTTP did; tokens are never logged.
- A `Refusal` says what went wrong (`missing`, `malformed`, `unknown token`, `unknown certificate`, `forbidden`, `rate limited`), the failure reason for metrics, a message for people and, when rate limited, how long to wait. The transports only translate it: HTTP into `401`, `403` or `429` with its `WWW-Authenticate` challenge, gRPC into `Unauthenticated`, `PermissionDenied` or `ResourceExhausted` with `ErrorInfo` and `RetryInfo`.
- The rules that drifted are settled once, for both transports:
  - The scheme is case-insensitive.
  - More than one `Authorization` header or `authorization` value is malformed and counts as an invalid attempt. Proxies and clients send one; two are either a bug or an attempt to have two parts of a chain read different credentials.
  - Every refusal is logged, by both transports.
  - Both transports send the specific message.
- The `Caller` the `Gate` returns gives the `discovery.Caller` and the registration-limit key, so the transports stop building them on their own.
- `api.Guard`, `api.NewGuard` and `grpcapi.Config` keep their signatures. They become thin adapters around a `Gate`, so nothing that builds them changes.

## Alternatives considered

- **Keep the copies and add the stream interceptor as a third.** Cheapest today, but every future fix has to be made three times, and the drift above shows that it is not.
- **Serve gRPC through the HTTP Guard** by translating gRPC metadata into an `http.Request`. It reuses code by faking a request, and the Guard writes HTTP responses, which gRPC cannot use.
- **Put the core in `internal/auth`.** `auth` loads and matches identities and has no dependencies inside Beacon. The core needs the rate limiter and the discovery caller, so it lives one level up and leaves `auth` as it is.

## Consequences

- One place decides who may call what; `Watch` and any later transport get the same rules for free.
- gRPC refusals now appear in the logs, and gRPC clients get the specific message HTTP clients get.
- A client that sends the `Authorization` header twice is now refused over HTTP too. No Beacon client does.

## Open questions

- None.
