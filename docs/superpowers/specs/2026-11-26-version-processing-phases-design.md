# Version Processing Phases Design

## Intent

The worker consumes `object.version.created` and only logs the version. Processing is going to grow into several steps (deduplication first; extraction, chunking and embedding later). This work turns the worker into a phased pipeline:

- **PostgreSQL holds the state.** A dedicated `version_processing` table has one row per object version and is the source of truth for where that version is in the pipeline and how it ended.
- **RabbitMQ drives delivery.** Each phase has its own queue, delayed-retry queues and dead-letter queue. RabbitMQ guarantees each version is processed and handles retries, failure parking and recovery after crashes.
- **The first phase is deduplication.**

Dedicated per-phase queues give traceability (in the management UI you can see which phase each version is in and which phase is failing) and maintainability (a phase is added by adding an enum value and a handler).

## Goals

- A `version_processing` table (Ent schema `VersionProcessing`) with enum `phase`, enum `status`, enum `skip_reason`, attempts, last error and timestamps.
- A per-phase RabbitMQ topology: work queue, delayed-retry queues with increasing delays, dead-letter queue.
- A phase pipeline in the worker: each phase handler runs, records the result in the table, then hands off to the next phase queue.
- Phase 1, `deduplication`: a version whose content matches an already completed version in the same bucket is marked `skipped` / `duplicate` and its pipeline stops.
- Redeliveries and replays are idempotent: the table decides whether work still needs doing.

## Non-goals

- Extraction, chunking, embeddings (only the enum/pipeline seam for them).
- Changing the storage layout (duplicate bytes stay on disk; no content-addressed storage).
- Hiding duplicates from the API or changing API responses.
- Exposing processing status over the HTTP API (possible later).
- A per-attempt history table; the row keeps the latest error only.
- An outbox on the upload side; publishing `object.version.created` stays fire-and-forget.
- Moving `Chunk` / `MetaData` / `ExactSearchValue` from Object to ObjectVersion. Later phases that produce results will need this; it is out of scope here.

## Anti-goals

- Matching duplicates across buckets or groups (would leak whether another tenant stored the same content).
- Re-running a phase whose completion is already recorded.
- A message that is retried forever.

## Approaches

1. **Per-phase queue + delayed-retry queues + per-phase DLQ (chosen).** Failures wait in a TTL'd retry queue before returning to the phase queue; after the last attempt the message is parked in the phase's DLQ. Handoff: commit row → publish next phase with publisher confirms → ack.
2. **Per-phase queue, immediate requeue + DLQ.** Today's "retry once, then park" per phase. Simpler, but immediate retries burn every attempt within seconds of an outage.
3. **Central coordinator queue.** Workers report "phase done" to a coordinator that dispatches the next phase. One place for the flow, but an extra process; more than the project needs.

The user chose approach 1.

## Design

### Data model: `VersionProcessing` (`internal/ent/schema/version_processing.go`)

| Field | Type | Notes |
|---|---|---|
| `id` | int | default |
| `version` | edge → ObjectVersion | unique, required, immutable; one row per version (unique index) |
| `phase` | enum | current phase: `deduplication` (more added later) |
| `status` | enum | `pending`, `running`, `retrying`, `completed`, `failed`, `skipped` |
| `skip_reason` | enum, optional | `duplicate`, `unsupported_content_type`; set only when `status = skipped`. Nothing in this work sets `unsupported_content_type`; it is a placeholder for later phases *(my call)* |
| `duplicate_of` | edge → ObjectVersion, optional | set when `skip_reason = duplicate`; `ON DELETE SET NULL` |
| `attempts` | int | attempts of the **current** phase; reset to 0 when moving to the next phase |
| `lease_until` | time, optional | set when a worker starts a phase (`now + WORKER_HANDLER_TIMEOUT`); a `running` row is only taken over by another delivery after it expires |
| `last_error` | text, optional | last failure message (truncated, e.g. 4 KB) |
| `created_at` / `updated_at` | time | |
| `started_at` / `finished_at` | time, optional | pipeline start (first `running`) and end (`completed`/`failed`/`skipped`) |

Status meaning:

- `pending`: queued for `phase`, not started.
- `running`: a worker is executing `phase`.
- `retrying`: `phase` failed, the message is waiting in a retry queue.
- `completed`: every phase finished. Terminal.
- `failed`: `phase` exhausted its attempts; the message is in that phase's DLQ. Terminal until replayed.
- `skipped`: the pipeline stopped early for `skip_reason`. Terminal.

Indexes: unique on `version`; `(status, phase)` for operational queries.

`skip_reason` validation: an Ent hook (or the worker's write helper) rejects `status = skipped` without a reason and a reason with any other status. *(my call: enforce in code, not a DB check constraint, to stay within Ent's generated migrations)*

Dedup lookup needs "completed versions in this bucket with this checksum and size": served by joining `version_processing` → `object_versions` → `objects`. An index on `object_versions (checksum_sha256, size)` is added. *(my call)*

**Deletion:** `delete` in `internal/modules/objects/repository.go` deletes `version_processing` rows for the object's versions before the versions. `duplicate_of` uses `ON DELETE SET NULL`, so deleting an original does not break duplicates in other objects. Duplicates of a deleted original stay `skipped/duplicate` and are not reprocessed; reprocessing them is deferred until later phases produce results. *(my call; the user proceeded without choosing otherwise)*

### Row creation

The API's `createVersion` transaction inserts the `version_processing` row (`phase = deduplication`, `status = pending`) together with the version. Every version therefore has a row even if the publish fails, and stuck `pending` rows are visible.

The worker upserts the row if missing (older data, or a version created before this change), so it never depends on the API having done it.

### Topology (`internal/events/topology.go`)

Phases are defined once in code (an ordered list matching the enum), and the topology is generated from that list. For each phase `<p>`:

| Name | Kind | Notes |
|---|---|---|
| `archio.events` | topic exchange | existing |
| `archio.processing.dlx` | direct exchange | dead-letter target for all phase queues |
| `archio.processing.retry` | direct exchange | target for retry publishes |
| `objects.processing.<p>` | durable quorum-or-classic queue | bound to `archio.events` on `object.processing.<p>`; `x-dead-letter-exchange: archio.processing.dlx`, `x-dead-letter-routing-key: <p>` |
| `objects.processing.<p>.retry.<n>` | durable queue, one per delay level | bound to `archio.processing.retry` on `<p>.<n>`; `x-message-ttl: delay[n]`; `x-dead-letter-exchange: archio.events`, `x-dead-letter-routing-key: object.processing.<p>` (expires back into the phase queue) |
| `objects.processing.<p>.dlq` | durable queue | bound to `archio.processing.dlx` on `<p>` |

Delay levels default to `5s, 30s, 2m` (so max attempts = 4: the first attempt plus 3 retries). *(my call: one retry queue per delay level instead of one retry queue with per-message expiration, because RabbitMQ only expires messages at the head of a queue, so a 2m message would hold back a 5s one behind it.)*

**Entry point:** the first phase queue (`objects.processing.deduplication`) is **also** bound to `archio.events` on `object.version.created`, so the API keeps publishing the same event unchanged.

**Old topology:** `objects.processing`, `objects.processing.dlq` and `archio.events.dlx` are no longer declared. Local setups need `docker compose down -v` (already the documented reset), or the old queues can be deleted in the management UI. *(my call: no migration code for the old queues)*

The API (publisher setup) and the worker both call `DeclareTopology`, as today.

### Message format

Phase messages reuse `ObjectVersionCreatedEvent` as the body, unchanged, so every phase has the bucket, checksum, content type, etc. without reloading them. Headers:

- `x-archio-phase`: the phase the message targets (informational; the queue identifies the phase).
- `x-archio-attempt`: 1-based attempt number for this phase; missing means 1.

### Consumer (`internal/events/consumer.go`)

The consumer becomes phase-aware: one AMQP channel and one `Consume` per phase queue, each with its own goroutines (`WORKER_CONCURRENCY` per phase *(my call)*). Handler signature:

```go
type PhaseHandler interface {
    Handle(ctx context.Context, phase Phase, attempt int, e ObjectVersionCreatedEvent) (Outcome, error)
}
```

`Outcome` is `Continue` (go to the next phase), `Stop` (the pipeline ended early, e.g. skipped), or `Done` (nothing to do: already recorded, or version deleted).

Settlement rules per delivery:

| Situation | Action |
|---|---|
| Body is not a valid event | `Nack(requeue=false)` → phase DLQ |
| Handler succeeds, `Continue`, more phases remain | publish to `object.processing.<next>` with publisher confirms, then `Ack` |
| Handler succeeds, `Continue` on last phase / `Stop` / `Done` | `Ack` |
| Publishing the next phase fails | `Nack(requeue=true)`: redelivery finds the phase recorded as done in the table and only re-publishes |
| Handler error, `attempt < maxAttempts` | publish a copy to `archio.processing.retry` with key `<p>.<attempt>` and `x-archio-attempt = attempt+1` (with confirms), then `Ack`; if that publish fails, `Nack(requeue=true)` |
| Handler error, `attempt = maxAttempts` | `Nack(requeue=false)` → phase DLQ |
| Handler panic | treated as a handler error |

Publisher confirms are required for both the next-phase and the retry publishes, so a message is only acked after its successor is safely in RabbitMQ.

`Run` keeps its current shutdown behaviour (finish in-flight handlers on cancel; `ErrDeliveriesClosed` when the broker stops delivering).

### Pipeline (`internal/worker`)

A `Pipeline` maps each phase to a `Phase` implementation and owns the table transitions around it:

1. Load the version. Missing (object deleted since) → log, `Done`.
2. Load or create the `version_processing` row, locked (`SELECT … FOR UPDATE`) inside a short transaction.
3. Decide from the row (the row, not the header, is authoritative for attempts) *(my call, from the builder check)*:
   - `completed` or `skipped` → `Done`.
   - row `phase` is past the message's phase → re-publish for the row's current phase if it is not terminal (covers "publish failed after commit"), then `Done`.
   - `failed` for this phase → this is a DLQ replay: restart the phase at attempt 1 (header ignored).
   - `running` for this phase with an unexpired `lease_until` → another delivery is working on it: `Done` (ack; that delivery owns the outcome).
   - message attempt (`x-archio-attempt`) lower than the row's `attempts` → stale duplicate (e.g. ack lost after a retry publish): `Done`.
   - otherwise (pending, retrying, or `running` with an expired lease = crash leftover) → run.
4. Set `status = running`, `phase = <p>`, `attempts = max(attempt, row.attempts)` (or 1 on replay), `lease_until`, `started_at` if unset; commit. The attempt number used for retry routing is this recorded value.
5. Run the phase.
6. Record the result in one transaction:
   - success, more phases → `phase = next`, `status = pending`, `attempts = 0`, `last_error = null` → `Continue`
   - success, last phase → `status = completed`, `finished_at` → `Continue`
   - skip → `status = skipped`, `skip_reason`, (`duplicate_of`), `finished_at` → `Stop`
   - error with attempts left → `status = retrying`, `last_error` → return error
   - error on last attempt → `status = failed`, `last_error`, `finished_at` → return error

The table is written before RabbitMQ is settled, so a crash between the two at worst redelivers a message that step 3 recognises.

### Phase 1: deduplication

Look for a different version that:
- is in the same bucket,
- has the same `checksum_sha256` and `size`,
- has a `version_processing` row with `status = completed`,
- prefer the earliest `created_at`.

Found → skip: `skip_reason = duplicate`, `duplicate_of = that version`, pipeline stops.
Not found → success: continue to the next phase. With deduplication as the only phase for now, the row ends `completed`.

Only `completed` originals count, so two identical uploads processed at the same time are both processed (no waiting or locking on each other). *(my call: rare, and correct either way)*

### Recovery

- **Worker crash mid-phase:** the unacked message returns to the queue; step 3 finds the row `running` for that phase; once `lease_until` has passed it runs the phase again (phases must be idempotent). If it arrives before the lease expires it is acked as a duplicate. To avoid losing it, a delivery that finds an unexpired lease *and* is a redelivery (`Redelivered = true`) is instead sent to the first retry queue, so it comes back after the lease expires. *(my call)*
- **Broker connection lost:** the worker exits non-zero and Compose restarts it (unchanged).
- **Parked messages:** moving messages from `objects.processing.<p>.dlq` back to `objects.processing.<p>` (management UI "move messages", or shovel) replays them. The replayed message still carries `x-archio-attempt = maxAttempts` and an `x-death` header; step 3 ignores both, sees the `failed` row for this phase and restarts it at attempt 1. *(my call: a replay counts as a fresh start of that phase)*
- **Stuck `pending` rows** (publish from the API lost): visible with a `status = pending` query. Re-publishing them is a possible future admin command, not part of this work.

### Config

New optional worker vars:
- `WORKER_RETRY_DELAYS`: comma-separated durations, default `5s,30s,2m`. Max attempts = number of delays + 1.

Both the API and the worker read it, because both declare the topology and queue arguments must match. *(my call)* A mismatch makes the second declare fail with `PRECONDITION_FAILED`, which surfaces at startup.

### Docker / README

- No new services. README: the per-phase queues, retry queues and DLQs, how to replay a DLQ from the management UI, the `version_processing` table and its statuses, `WORKER_RETRY_DELAYS`, and the need for a fresh volume (`docker compose down -v`).

## Testing

- **Schema/unit:** status/skip_reason consistency rule; `deleteObject` removes processing rows; deleting an original sets `duplicate_of` to null.
- **Consumer unit (fake acknowledger/publisher):** success hands off and acks; failure goes to the right retry key with incremented attempt; last attempt dead-letters; failed next-phase publish requeues; invalid body dead-letters; panic is an error.
- **Pipeline (DB, `testutil.OpenDB`):** row created if missing; terminal row → `Done`; redelivery after recorded phase → only re-publish; dedup finds a completed duplicate in the same bucket → `skipped/duplicate/duplicate_of`; same content in another bucket is not a duplicate; a non-completed match is not a duplicate; failure transitions to `retrying`, then `failed` on the last attempt.
- **Integration (RabbitMQ, skips if unavailable):** an `object.version.created` publish reaches the deduplication queue and the row ends `completed`; a handler that keeps failing goes through the retry queues (with short test delays) into `objects.processing.deduplication.dlq` and the row ends `failed`; topology declaration is idempotent.

## Left to the builder

- Package layout inside `internal/worker` (e.g. `pipeline.go`, `phases/dedup.go`), and whether `Phase` enum values live in `internal/events` or a small shared package.
- Classic vs quorum queues (classic matches today's setup).
- Log fields and messages.
- How `x-archio-attempt` is parsed (int32/int64 header types).
