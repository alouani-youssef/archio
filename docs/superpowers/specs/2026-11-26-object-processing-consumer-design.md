# Object Processing Consumer Design

## Intent

Uploads already store the bytes and publish `object.version.created` to the `archio.events` topic exchange, but nothing consumes it, so those messages are dropped. This work adds a durable queue bound to that routing key and a separate worker process that consumes it. It is the plumbing that later metadata extraction, processing and chunking will plug into.

## Goals

- A durable queue bound to `archio.events` with routing key `object.version.created`.
- A dead-letter setup so messages that keep failing are parked, not redelivered forever.
- A `cmd/worker` binary that consumes the queue and dispatches each decoded event to a handler.
- Manual acks, bounded prefetch, graceful shutdown that finishes in-flight messages.
- A `worker` service in Docker Compose.

## Non-goals

- Metadata extraction, content processing, chunking or embeddings (the handler is a seam for them; the initial handler only loads the version and logs it).
- An outbox / guaranteed publish on the upload side. Publishing stays fire-and-forget.
- In-process reconnection logic.

## Approaches

1. **Separate worker binary `cmd/worker` (chosen).** Reuses config, broker, database and storage packages; runs only the consumer. Heavy future processing can't slow or crash the API, and the worker scales independently. Costs one more binary and Compose service.
2. **Consumer goroutine inside the API process.** Simplest to run, but processing competes with HTTP traffic and would likely be split out later.
3. **One binary with a `RUN_WORKER` flag.** Flexible but doubles startup paths; not worth it at this size.

The user chose approach 1.

## Design

### Topology (`internal/events`)

| Name | Kind | Notes |
|---|---|---|
| `archio.events` | topic exchange | existing |
| `objects.processing` | durable queue | bound to `archio.events` on `object.version.created`; `x-dead-letter-exchange: archio.events.dlx` |
| `archio.events.dlx` | durable fanout exchange | dead-letter target |
| `objects.processing.dlq` | durable queue | bound to `archio.events.dlx` |

A single `DeclareTopology(channel)` function declares all of it idempotently. **Both the API (at publisher setup) and the worker call it**, so the queue exists as soon as the API starts and uploads made while the worker is down are kept, not dropped. *(my call)*

### Consumer (`internal/events/consumer.go`)

- `Handler` interface: `Handle(ctx context.Context, e ObjectVersionCreatedEvent) error`.
- `Consumer` opens its own channel, sets QoS prefetch to `WORKER_CONCURRENCY` (default 4), and runs that many goroutines pulling from the delivery channel.
- Ack rules *(my call)*:
  - handler succeeds → `Ack`.
  - body isn't valid JSON for the event → `Nack(requeue=false)` → DLQ immediately (retrying can't help).
  - handler error on first delivery → `Nack(requeue=true)`; on a redelivery (`Redelivered == true`) → `Nack(requeue=false)` → DLQ. So one retry, then park.
  - handler panics are recovered and treated as errors.
- Each handler call gets a timeout (`WORKER_HANDLER_TIMEOUT`, default 5m).
- `Run(ctx)` returns when ctx is cancelled (after in-flight handlers finish) or when the delivery channel closes (connection lost).

### Worker binary (`cmd/worker`, wiring in `internal/worker`)

- Loads config, opens PostgreSQL, RabbitMQ and local storage. It does **not** run migrations (the API owns the schema) and does not open Redis. *(my call)*
- Runs until SIGINT/SIGTERM, then cancels and drains.
- If the broker connection drops, the worker exits non-zero and Compose (`restart: unless-stopped`) restarts it. No reconnect loop in code. *(my call)*
- Initial handler: loads the `ObjectVersion` by ID; missing version (object deleted since) → log and ack; otherwise log "received version X" and ack. This is the seam for extraction/chunking.

### Config

- New optional vars: `WORKER_CONCURRENCY` (default 4), `WORKER_HANDLER_TIMEOUT` (default `5m`).
- The worker must not require API-only settings (`ROOT_USERNAME`/`ROOT_PASSWORD`, TLS, `APP_PORT`). The builder decides how (e.g. a worker-specific load/validate path).

### Docker

- Dockerfile builds both `archio-api` and `archio-worker`.
- Compose `worker` service: same image, `command: ["./archio-worker"]`, same DB/broker/storage env, `object_data` mounted read-only at `/data/objects`, depends on postgres, rabbitmq and `api` (so migrations have run).

## Testing

- Unit: ack/nack/requeue decisions against a fake delivery acknowledger; panic recovery; invalid JSON goes to DLQ.
- Integration (skips if RabbitMQ is unavailable, like the existing publisher tests): publish an event → handler receives it; handler fails twice → message lands in `objects.processing.dlq`; topology declaration is idempotent.

## Left to the builder

- Exact package layout under `internal/worker`, log format, and how the worker config subset is loaded.
- README updates (worker service, new env vars, the DLQ and how to inspect it in the management UI).
