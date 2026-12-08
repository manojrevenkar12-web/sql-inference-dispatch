# 0005 Standard library only; REST instead of gRPC

## Context
The service would naturally speak gRPC. The environment this was built in could not download Go modules (the module proxy was refused by network policy), so `google.golang.org/grpc` and Protobuf were not available.

## Decision
Build on the Go standard library: `net/http` with JSON, `log/slog`, a hand-written Prometheus text endpoint. Keep the transport out of the engine so a gRPC server replaces `internal/server` only.

## Consequences
No dependency updates to track, and the build works offline. The API is JSON over HTTP/1.1, which is slower to encode for large statements than Protobuf; for statements of millions of rows the client should stream rows rather than send one request body.
