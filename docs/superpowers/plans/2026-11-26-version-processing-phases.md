# Version Processing Phases Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Turn the worker into a phased pipeline whose state lives in a `version_processing` table and whose delivery, retries and dead-lettering run on per-phase RabbitMQ queues, with deduplication as the first phase.

**Architecture:** `internal/events` owns phases-as-names, the generated per-phase topology, confirm-mode publishing and a phase-aware consumer that settles deliveries from a handler `Result`. `internal/worker` owns the `Pipeline` (row state machine around each phase) and the `Deduplication` phase. The API creates the row with the version and deletes it with the object.

**Tech Stack:** Go 1.25, Ent (PostgreSQL), amqp091-go (RabbitMQ), standard `testing`.

**Spec:** `docs/superpowers/specs/2026-11-26-version-processing-phases-design.md`

## Global Constraints

- Work on a branch: `git checkout -b feat/version-processing-phases` before Task 1.
- Commit messages: conventional (`feat:`, `test:`, `docs:`), **no** Co-authored-by trailers or any mention of Claude.
- Table name `version_processing`; one row per version (unique on the version edge).
- Phase enum values: `deduplication`. Status: `pending, running, retrying, completed, failed, skipped`. Skip reason: `duplicate, unsupported_content_type` (only `duplicate` is set in this work).
- `skip_reason` is set iff `status = skipped`; `duplicate_of` is set iff `skip_reason = duplicate`.
- `last_error` truncated to 4096 bytes.
- `WORKER_RETRY_DELAYS` default `5s,30s,2m`; max attempts = len(delays) + 1. Read by both API and worker.
- Names (for phase `<p>`, delay level `<n>` 1-based): queue `objects.processing.<p>`, routing key `object.processing.<p>`, retry exchange `archio.processing.retry` (direct), retry queue `objects.processing.<p>.retry.<n>` bound on `<p>.<n>`, DLX `archio.processing.dlx` (direct), DLQ `objects.processing.<p>.dlq` bound on `<p>`. First phase queue also bound to `object.version.created`.
- Headers: `x-archio-phase` (string), `x-archio-attempt` (1-based int; missing = 1).
- Dedup match: same bucket, same `checksum_sha256` and `size`, different version, row `status = completed`, earliest `created_at` wins.
- Integration tests skip when Postgres/RabbitMQ are unreachable, like existing tests. Run deps with `docker compose up -d postgres rabbitmq` and reset with `docker compose down -v` (old `objects.processing` queues conflict otherwise).

## Review Focus

1. **Ack lost after a retry publish** → the original is redelivered at attempt n while a copy waits at n+1: the stale one must be acked without running the phase (Task 6, `TestPipeline_StaleAttemptIsDropped`).
2. **Version deleted between upload and processing** → acked, no row created, no error (Task 6, `TestPipeline_MissingVersionIsDone`).
3. **DLQ replay of a failed version** → the phase restarts at attempt 1, and a failure goes to the first retry queue, not straight back to the DLQ (Task 6 `TestPipeline_ReplayRestartsFailedPhase`, Task 5 `TestSettle_ErrorUsesResultAttempt`).
4. **Redelivery while another worker holds the lease** (consumer crash before ack, handler still running elsewhere) → delayed through the first retry queue, not acked away (Task 6 `TestPipeline_ActiveLeaseRedeliveredIsDelayed`).
5. **Two deliveries racing to create a missing row** → one row, no unique-constraint error surfaced (Task 6 `TestPipeline_ConcurrentRowCreation`).

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/config/config.go` | `WorkerConfig.RetryDelays`, loaded/validated for API and worker |
| `internal/ent/generate.go` | enable `sql/lock` and `sql/upsert` features |
| `internal/ent/schema/version_processing.go` (new) | `VersionProcessing` schema |
| `internal/ent/schema/object_version.go` | `processing` + `duplicates` edges, checksum/size index |
| `internal/modules/objects/repository.go` | create row in `createVersion`, delete rows in `delete` |
| `internal/events/phase.go` (new) | `Phase`, ordered `Phases`, `Next` |
| `internal/events/topology.go` | rewritten: generated per-phase topology |
| `internal/events/publisher.go` | `NewPublisher(b, topo)`; `confirmPublisher` |
| `internal/events/consumer.go` | rewritten: phase-aware consume + settlement |
| `internal/worker/pipeline.go` (new) | row state machine (`Pipeline.Handle`) |
| `internal/worker/dedup.go` (new) | `Deduplication` phase |
| `internal/worker/handler.go` | deleted (replaced by pipeline) |
| `internal/worker/worker.go`, `internal/app/app.go` | wiring |
| `README.md`, `.env.example` | docs |

---

### Task 1: `WORKER_RETRY_DELAYS` config

**Files:**
- Modify: `internal/config/config.go` (`WorkerConfig`, `loadWorker`, `LoadFrom`, `Validate`, `ValidateWorker`)
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces: `WorkerConfig.RetryDelays []time.Duration`; `LoadFrom` now also sets `cfg.Worker = loadWorker(env)` and `Validate` checks the delays (API needs them for topology). `defaultWorkerRetryDelays = []time.Duration{5*time.Second, 30*time.Second, 2*time.Minute}`.

- [ ] **Step 1: Write failing tests** in `config_test.go`, following the file's existing env-map style:
  - `TestLoadWorker_RetryDelaysDefault`: unset → `[]time.Duration{5s, 30s, 2m}`.
  - `TestLoadWorker_RetryDelaysParsed`: `"1s, 10s"` → `[1s, 10s]` (spaces trimmed).
  - `TestLoadWorker_RetryDelaysInvalid`: each of `"abc"`, `"1s,,2s"`, `"0s"`, `"-1s"`, `","` → error containing `WORKER_RETRY_DELAYS`.
  - `TestLoad_APIReadsRetryDelays`: full API env + `WORKER_RETRY_DELAYS=3s` → `cfg.Worker.RetryDelays == [3s]`.
- [ ] **Step 2: Run** `go test ./internal/config/ -run 'RetryDelays|APIReadsRetryDelays' -v` → FAIL (field missing).
- [ ] **Step 3: Implement.** Invalid input becomes `nil` in `loadWorker` (matching the existing "invalid becomes zero" convention); a shared `validateWorker(w WorkerConfig) []error` rejects empty/non-positive delays and is called from both `Validate` and `ValidateWorker`. Keep the existing Concurrency/HandlerTimeout checks inside it, but only `ValidateWorker` must require them; `Validate` (API) checks only `RetryDelays`.
- [ ] **Step 4: Run** `go test ./internal/config/ -v` → PASS.
- [ ] **Step 5: Commit** `feat(config): add WORKER_RETRY_DELAYS`.

---

### Task 2: `VersionProcessing` schema

**Files:**
- Modify: `internal/ent/generate.go` → `//go:generate go run entgo.io/ent/cmd/ent generate --feature sql/lock,sql/upsert ./schema`
- Create: `internal/ent/schema/version_processing.go`
- Modify: `internal/ent/schema/object_version.go`
- Regenerate: `internal/ent/...`
- Test: `internal/database/schema_test.go` (existing schema tests live here)

**Interfaces:**
- Produces (generated): `client.VersionProcessing`, package `versionprocessing` with `PhaseDeduplication`, `StatusPending|Running|Retrying|Completed|Failed|Skipped`, `SkipReasonDuplicate|SkipReasonUnsupportedContentType`; `ObjectVersion` edges `processing` (unique) and `duplicates`; `VersionProcessing` edges `version` (required, unique, immutable) and `duplicate_of` (optional, unique). `.ForUpdate()` on queries and `.OnConflict…()` on creates.

Fields (all from the spec table): `phase` enum, `status` enum default `pending`, `skip_reason` enum `Optional().Nillable()`, `attempts` int `Default(0).NonNegative()`, `last_error` text `Optional().Nillable()`, `lease_until`/`started_at`/`finished_at` time `Optional().Nillable()`, `created_at` immutable default now, `updated_at` default now + update default. Annotation `entsql.Annotation{Table: "version_processing"}`. Indexes: `index.Edges("version").Unique()`, `index.Fields("status", "phase")`.

Edges on `ObjectVersion`: `edge.To("processing", VersionProcessing.Type).Unique()`, `edge.To("duplicates", VersionProcessing.Type).Annotations(entsql.OnDelete(entsql.SetNull))`. On `VersionProcessing`: `edge.From("version", ObjectVersion.Type).Ref("processing").Unique().Required().Immutable()`, `edge.From("duplicate_of", ObjectVersion.Type).Ref("duplicates").Unique()`. Add `index.Fields("checksum_sha256", "size")` to `ObjectVersion.Indexes`.

- [ ] **Step 1: Write failing tests** in `schema_test.go` using `testutil.OpenDB`:
  - `TestVersionProcessing_OnePerVersion`: creating a second row for the same version → `ent.IsConstraintError`.
  - `TestVersionProcessing_Defaults`: new row → `Status == StatusPending`, `Attempts == 0`, `SkipReason == nil`.
  - `TestVersionProcessing_DuplicateOfSetNullOnDelete`: row A `duplicate_of` version B (different object); delete B's processing row and B → A still exists, `QueryDuplicateOf().Exist() == false`.
- [ ] **Step 2: Run** `go test ./internal/database/ -run VersionProcessing -v` → FAIL (does not compile).
- [ ] **Step 3: Implement schema and run** `go generate ./internal/ent`.
- [ ] **Step 4: Run** `go build ./... && go test ./internal/database/ -v` → PASS (needs a fresh DB volume).
- [ ] **Step 5: Commit** `feat(ent): add version_processing table`.

---

### Task 3: API creates and deletes processing rows

**Files:**
- Modify: `internal/modules/objects/repository.go` (`createVersion`, `delete`)
- Test: `internal/modules/objects/repository_test.go` (create if absent; follow existing objects tests' setup)

**Interfaces:**
- Consumes: Task 2 generated client.
- Produces: every version created through the API has a row `phase=deduplication, status=pending`.

- [ ] **Step 1: Write failing tests:**
  - `TestCreateVersion_CreatesPendingProcessingRow`: after `createVersion`, `v.QueryProcessing().Only()` has `Phase == PhaseDeduplication`, `Status == StatusPending`.
  - `TestDelete_RemovesProcessingRows`: object with two versions (both with rows) → after `delete`, `client.VersionProcessing.Query().Where(versionprocessing.HasVersionWith(objectversion.IDIn(ids...))).Count() == 0` and no FK error.
- [ ] **Step 2: Run** `go test ./internal/modules/objects/ -run 'ProcessingRow|RemovesProcessing' -v` → FAIL.
- [ ] **Step 3: Implement.** In `createVersion`, after the version insert: `tx.VersionProcessing.Create().SetVersion(v).SetPhase(versionprocessing.PhaseDeduplication).Exec(ctx)`. In `delete`, before deleting versions: `tx.VersionProcessing.Delete().Where(versionprocessing.HasVersionWith(objectversion.HasObjectWith(ofObject))).Exec(ctx)`.
- [ ] **Step 4: Run** `go test ./internal/modules/... -v` → PASS.
- [ ] **Step 5: Commit** `feat(objects): track processing state per version`.

---

### Task 4: Phases, per-phase topology, confirm publishing

**Files:**
- Create: `internal/events/phase.go`
- Rewrite: `internal/events/topology.go`
- Modify: `internal/events/publisher.go`, `internal/app/app.go:69`
- Test: `internal/events/topology_test.go` (new), `internal/events/publisher_test.go` (update `NewPublisher` calls)

**Interfaces:**
- Produces:
  ```go
  type Phase string
  const PhaseDeduplication Phase = "deduplication"
  var Phases = []Phase{PhaseDeduplication}            // pipeline order
  func (p Phase) Next() (Phase, bool)                 // next in Phases; false on last/unknown

  const (
      HeaderPhase   = "x-archio-phase"
      HeaderAttempt = "x-archio-attempt"
  )

  type Topology struct {
      Prefix      string          // "" in production; tests use "test.<id>." to isolate names and keys
      Phases      []Phase
      RetryDelays []time.Duration
      EntryKey    string          // ObjectVersionCreated
  }
  func NewTopology(retryDelays []time.Duration) Topology
  func (t Topology) Declare(ch topologyChannel) error
  func (t Topology) Queue(p Phase) string
  func (t Topology) RoutingKey(p Phase) string        // "<prefix>object.processing.<p>"
  func (t Topology) RetryExchange() string            // "<prefix>archio.processing.retry"
  func (t Topology) RetryKey(p Phase, level int) string
  func (t Topology) RetryQueue(p Phase, level int) string
  func (t Topology) DeadLetterExchange() string       // "<prefix>archio.processing.dlx"
  func (t Topology) DeadLetterQueue(p Phase) string
  func (t Topology) MaxAttempts() int                 // len(RetryDelays)+1

  func NewPublisher(b *Broker, topo Topology) (*AMQPPublisher, error)

  // confirmPublisher publishes on a channel in confirm mode and waits for the
  // broker ack; a nack or closed channel is an error. Goroutine-safe.
  type confirmPublisher struct{ ... }
  func newConfirmPublisher(conn *amqp.Connection) (*confirmPublisher, error)
  func (p *confirmPublisher) Publish(ctx context.Context, exchange, key string, headers amqp.Table, body []byte) error
  func (p *confirmPublisher) Close() error
  ```
  Retry queue args: `x-message-ttl` = delay in ms (int64), `x-dead-letter-exchange: archio.events`, `x-dead-letter-routing-key: RoutingKey(p)`. Phase queue args: `x-dead-letter-exchange: DeadLetterExchange()`, `x-dead-letter-routing-key: <prefix><p>`. Remove `ProcessingQueue`, `ProcessingDeadLetterQueue`, the old `DeadLetterExchange` const, `DefaultTopology`, `DeclareTopology`. Use `PublishWithDeferredConfirmWithContext` + `WaitContext` for confirms.

- [ ] **Step 1: Write failing tests** in `topology_test.go`:
  - `TestTopologyNames`: `NewTopology([]time.Duration{5s,30s,2m})` → `Queue(PhaseDeduplication) == "objects.processing.deduplication"`, `RoutingKey == "object.processing.deduplication"`, `RetryQueue(…,2) == "objects.processing.deduplication.retry.2"`, `RetryKey(…,2) == "deduplication.2"`, `DeadLetterQueue == "objects.processing.deduplication.dlq"`, `MaxAttempts() == 4`.
  - `TestPhaseNext`: `PhaseDeduplication.Next()` → `("", false)`; `Phase("nope").Next()` → `false`.
  - `TestTopologyDeclare_Idempotent` (integration): declaring a prefixed topology twice succeeds.
  - `TestTopology_RetryQueueExpiresIntoPhaseQueue` (integration): prefixed topology with delay `200ms`; publish to `RetryExchange()` key `RetryKey(p,1)`; within 3s the message is gettable (`ch.Get`) from `Queue(p)`.
  - `TestTopology_EntryKeyReachesFirstPhase` (integration): publish on `archio.events` with the prefixed topology's `EntryKey` (set to a prefixed key in the test) → message in `Queue(Phases[0])`.
  - `TestConfirmPublisher_Publish` (integration): publish to a declared queue returns nil and the message is there; publishing to a non-existent exchange returns an error.
- [ ] **Step 2: Run** `go test ./internal/events/ -run 'Topology|PhaseNext|ConfirmPublisher' -v` → FAIL (compile).
- [ ] **Step 3: Implement**, update `NewPublisher` callers (`app.go` passes `events.NewTopology(cfg.Worker.RetryDelays)`), and delete the old consumer integration tests that reference the removed names (Task 5 rewrites them).
- [ ] **Step 4: Run** `go test ./internal/events/ -v && go build ./...` → PASS. (The consumer still compiles only after Task 5; if needed, land Tasks 4–5 in one commit.)
- [ ] **Step 5: Commit** `feat(events): per-phase topology with delayed retries`.

---

### Task 5: Phase-aware consumer and settlement

**Files:**
- Rewrite: `internal/events/consumer.go`
- Rewrite: `internal/events/consumer_test.go` (keep `fakeAcknowledger`, `quietLogger`)

**Interfaces:**
- Consumes: Task 4 `Topology`, `Phase`, `confirmPublisher`.
- Produces:
  ```go
  type Message struct {
      Phase       Phase
      Attempt     int  // from HeaderAttempt; 1 when missing or not a positive integer
      Redelivered bool
      Event       ObjectVersionCreatedEvent
  }
  type Result struct {
      Next    Phase // publish the event to this phase before acking; "" = just ack
      Delay   bool  // send to retry level 1 with the same attempt, then ack
      Attempt int   // on error: the attempt the handler recorded; 0 = use Message.Attempt
  }
  type Handler interface { Handle(ctx context.Context, m Message) (Result, error) }
  type HandlerFunc func(ctx context.Context, m Message) (Result, error)

  type ConsumerOptions struct {
      Concurrency    int           // goroutines and prefetch per phase; default 1
      HandlerTimeout time.Duration
      Logger         *slog.Logger
      Topology       Topology      // required
  }
  func NewConsumer(b *Broker, h Handler, opts ConsumerOptions) (*Consumer, error)
  func (c *Consumer) Run(ctx context.Context) error   // same shutdown semantics as today, across all phase queues
  func (c *Consumer) Close() error
  ```
  Internals: one channel + `Consume` per phase queue (Qos = Concurrency), one shared `confirmPublisher`. Settlement goes through an internal `publisher` interface (`Publish(ctx, exchange, key string, headers amqp.Table, body []byte) error`) so unit tests use a fake.

Settlement (exactly the spec table):

| Case | Publish | Then |
|---|---|---|
| invalid body / nil versionId | – | `Nack(false,false)` |
| ok, `Delay` | retry exchange, `RetryKey(p,1)`, `HeaderAttempt = m.Attempt` | `Ack` |
| ok, `Next != ""` | `archio.events`, `RoutingKey(Next)`, `HeaderPhase = Next`, no attempt header | `Ack` |
| ok, otherwise | – | `Ack` |
| error, `a < MaxAttempts` (a = `Result.Attempt` or `m.Attempt`) | retry exchange, `RetryKey(p,a)`, `HeaderAttempt = a+1`, `HeaderPhase = p` | `Ack` |
| error, `a >= MaxAttempts` | – | `Nack(false,false)` |
| any publish fails | – | `Nack(false,true)` |
| panic | treated as error with `m.Attempt` | |

- [ ] **Step 1: Write failing unit tests** (fake acknowledger + fake publisher recording `exchange, key, headers`), topology `NewTopology([]time.Duration{time.Second, 2*time.Second})` (MaxAttempts 3):
  - `TestSettle_InvalidBodyDeadLetters`: `nack requeue=false`, no publish.
  - `TestSettle_NextPhasePublishesThenAcks`: `Result{Next: "x"}` → one publish key `object.processing.x`, then `ack`.
  - `TestSettle_DelaySendsToFirstRetryLevel`: `Result{Delay:true}`, attempt 2 → key `deduplication.1`, header attempt 2, `ack`.
  - `TestSettle_ErrorRetriesWithIncrementedAttempt`: attempt 1 error → key `deduplication.1`, header 2, `ack`; attempt 2 → key `deduplication.2`, header 3.
  - `TestSettle_ErrorOnLastAttemptDeadLetters`: attempt 3 → `nack requeue=false`, no publish.
  - `TestSettle_ErrorUsesResultAttempt`: message attempt 3 (replayed), `Result{Attempt: 1}` + error → key `deduplication.1`, header 2, `ack`.
  - `TestSettle_PublishFailureRequeues`: fake publisher errors for both the Next and retry cases → `nack requeue=true`.
  - `TestSettle_PanicIsError`: panicking handler on attempt 1 → retry publish.
  - `TestMessageAttemptHeader`: header absent → 1; `int32(2)`, `int64(3)`, `int(4)` → 2,3,4; `"x"` or `0` → 1.
  - Keep/port `TestConsumerProcess_HandlerTimeoutAndShutdown`, `TestConsumerServe`, `TestConsumerServe_RunsConcurrently`.
- [ ] **Step 2: Write failing integration tests** (prefixed topology, delays `100ms,100ms`):
  - `TestConsumer_HandsOffToHandler`: publish on entry key → handler gets `Message{Phase: deduplication, Attempt: 1}`.
  - `TestConsumer_FailingHandlerGoesThroughRetriesToDLQ`: handler always errors → handler called 3 times with attempts 1,2,3; message ends in `DeadLetterQueue(p)`.
- [ ] **Step 3: Run** `go test ./internal/events/ -v` → FAIL.
- [ ] **Step 4: Implement.**
- [ ] **Step 5: Run** `go test ./internal/events/ -race -v` → PASS.
- [ ] **Step 6: Commit** `feat(events): phase-aware consumer with retry routing`.

---

### Task 6: Pipeline state machine

**Files:**
- Create: `internal/worker/pipeline.go`
- Delete: `internal/worker/handler.go`, `internal/worker/handler_test.go`
- Test: `internal/worker/pipeline_test.go`

**Interfaces:**
- Consumes: Task 2 client, Task 5 `events.Message`/`events.Result`.
- Produces:
  ```go
  // Phase runs one processing step. It must be idempotent.
  type Phase interface {
      Run(ctx context.Context, v *ent.ObjectVersion, e events.ObjectVersionCreatedEvent) (PhaseOutcome, error)
  }
  // PhaseOutcome zero value = success. Skip set = stop the pipeline as skipped.
  type PhaseOutcome struct {
      Skip        *versionprocessing.SkipReason
      DuplicateOf *uuid.UUID
  }
  type PipelineOptions struct {
      Phases      map[events.Phase]Phase
      MaxAttempts int
      LeaseTTL    time.Duration          // worker passes WORKER_HANDLER_TIMEOUT
      Now         func() time.Time       // default time.Now
      Logger      *slog.Logger
  }
  func NewPipeline(client *ent.Client, opts PipelineOptions) *Pipeline
  func (p *Pipeline) Handle(ctx context.Context, m events.Message) (events.Result, error) // implements events.Handler
  ```

Algorithm (spec "Pipeline" steps 1–6). Claim in one tx with `ForUpdate()`:
1. Load version; not found → `Result{}`, nil.
2. Row: query by version `ForUpdate`; missing → create with `OnConflict(sql.ConflictColumns(versionprocessing.VersionColumn)).DoNothing()` then re-query `ForUpdate`.
3. Decide (row is authoritative): `completed|skipped` → `Result{}`. Row phase index > message phase index → `Result{Next: row.Phase}` when row not terminal, else `Result{}`. `failed` for this phase → run with attempt 1. `running` for this phase and `lease_until > now` → `Result{Delay: m.Redelivered}` (non-redelivered = duplicate → ack). `m.Attempt < row.Attempts` → `Result{}`. Else run with attempt `max(m.Attempt, row.Attempts)`.
4. Set `running`, phase, attempts, `lease_until = now + LeaseTTL`, `started_at` if nil; commit.
5. Run phase (outside the tx).
6. Record (one tx): success+next → `phase=next, status=pending, attempts=0, last_error=nil, lease_until=nil`, return `Result{Next: next}`; success+last → `completed, finished_at`, `Result{}`; skip → `skipped, skip_reason, duplicate_of, finished_at`, `Result{}`; error with `attempt < MaxAttempts` → `retrying, last_error`; else `failed, last_error, finished_at`. On error return `Result{Attempt: attempt}, err`. A write helper rejects skip without reason or reason without skip. A phase missing from `Phases` → error. If step 6's write fails, return the write error (message retries; phase reruns idempotently).

- [ ] **Step 1: Write failing tests** (`testutil.OpenDB`, a fake `Phase` counting calls and returning a configured outcome/error, fixed `Now`, `MaxAttempts: 3`, `LeaseTTL: time.Minute`). Helper creates group/bucket/object/version like the old `handler_test.go`.
  - `TestPipeline_EnumMatchesPhases`: `versionprocessing.PhaseValidator(versionprocessing.Phase(p))` is nil for every `p` in `events.Phases`.
  - `TestPipeline_MissingVersionIsDone`: random uuid → `Result{}`, nil, zero rows.
  - `TestPipeline_CreatesMissingRow`: version without row → after success row `completed`, `started_at`/`finished_at` set.
  - `TestPipeline_SuccessOnLastPhaseCompletes`: row `completed`, `attempts == 1`, `last_error == nil`, `Result{}`.
  - `TestPipeline_SkipRecordsReasonAndDuplicate`: outcome skip duplicate of version B → row `skipped`, `skip_reason == duplicate`, `duplicate_of == B`.
  - `TestPipeline_TerminalRowNotRerun`: row `completed` → phase not called.
  - `TestPipeline_ErrorMarksRetrying`: attempt 1 error → row `retrying`, `last_error` set, `Result.Attempt == 1`, err non-nil.
  - `TestPipeline_ErrorOnLastAttemptMarksFailed`: attempt 3 → row `failed`, `finished_at` set.
  - `TestPipeline_LastErrorTruncated`: 10 000-byte error → stored `len == 4096`.
  - `TestPipeline_ReplayRestartsFailedPhase`: row `failed` attempts 3, message attempt 3 → phase runs; on error `Result.Attempt == 1`, row `retrying` attempts 1.
  - `TestPipeline_StaleAttemptIsDropped`: row `retrying` attempts 2, message attempt 1 → phase not called, `Result{}`.
  - `TestPipeline_ActiveLeaseRedeliveredIsDelayed`: row `running`, lease in the future, `Redelivered: true` → `Result{Delay: true}`, phase not called; `Redelivered: false` → `Result{}`.
  - `TestPipeline_ExpiredLeaseReruns`: row `running`, lease in the past → phase called.
  - `TestPipeline_ConcurrentRowCreation`: 2 goroutines `Handle` the same version without a row → both return without a constraint error, exactly one row.
- [ ] **Step 2: Run** `go test ./internal/worker/ -run Pipeline -v` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/worker/ -race -v` → PASS.
- [ ] **Step 5: Commit** `feat(worker): processing pipeline backed by version_processing`.

---

### Task 7: Deduplication phase, wiring, docs

**Files:**
- Create: `internal/worker/dedup.go`, `internal/worker/dedup_test.go`
- Modify: `internal/worker/worker.go`, `cmd/worker/main.go` (log retry delays), `README.md`, `.env.example`

**Interfaces:**
- Consumes: Task 6 `Phase`, `PhaseOutcome`, `NewPipeline`; Task 5 `NewConsumer`; Task 4 `NewTopology`.
- Produces: `type Deduplication struct{ client *ent.Client }`, `func NewDeduplication(client *ent.Client) *Deduplication`, implementing `Phase`. `worker.New` builds `topo := events.NewTopology(cfg.Worker.RetryDelays)`, `NewPipeline(client, PipelineOptions{Phases: {PhaseDeduplication: NewDeduplication(client)}, MaxAttempts: topo.MaxAttempts(), LeaseTTL: cfg.Worker.HandlerTimeout, Logger})`, and `NewConsumer(broker, pipeline, {…, Topology: topo})`.

Query: versions where `id != v.ID`, `checksum_sha256 = v.ChecksumSha256`, `size = v.Size`, `HasObjectWith(object.HasBucketWith(bucket.ID(e.BucketID)))`, `HasProcessingWith(versionprocessing.StatusEQ(StatusCompleted))`, order `created_at ASC, id ASC`, `First`. Use the bucket from the version's object (not only the event) if the event's `BucketID` is 0.

- [ ] **Step 1: Write failing tests** (`dedup_test.go`, DB):
  - `TestDedup_CompletedSameBucketIsDuplicate`: B completed, A same checksum+size in another object of the same bucket → `Skip == duplicate`, `DuplicateOf == B.ID`.
  - `TestDedup_EarliestCompletedWins`: two completed matches → the older one.
  - `TestDedup_OtherBucketIsNotDuplicate` → zero outcome.
  - `TestDedup_NotCompletedIsNotDuplicate`: match with row `running`/`failed`/`skipped` → zero outcome.
  - `TestDedup_SizeMismatchIsNotDuplicate` → zero outcome.
  - `TestDedup_SelfIsNotDuplicate`: only A itself completed (replay) → zero outcome.
  - `TestDefaultPhasesCoverAllPhases`: `defaultPhases(client)` (the map `worker.New` uses, `func defaultPhases(client *ent.Client) map[events.Phase]Phase`) has an entry for every `events.Phases` value.
- [ ] **Step 2: Write failing end-to-end test** `TestWorker_EndToEnd` in `internal/worker/worker_test.go` (skips without Postgres or RabbitMQ): prefixed topology with short delays; create version + pending row, publish its event on the entry key, run the consumer with the real pipeline; within 5s the row is `completed`. Upload a second version with identical checksum/size in the same bucket → its row ends `skipped/duplicate` with `duplicate_of` = the first.
- [ ] **Step 3: Run** `go test ./internal/worker/ -run 'Dedup|EndToEnd' -v` → FAIL.
- [ ] **Step 4: Implement** dedup and wiring; build passes with `go build ./...`.
- [ ] **Step 5: Run** `go test ./... -race` → PASS (with `docker compose up -d postgres rabbitmq` on a fresh volume).
- [ ] **Step 6: Docs.** `.env.example`: `WORKER_RETRY_DELAYS=5s,30s,2m`. README worker section: per-phase queues/retry queues/DLQs and their names, the `version_processing` table with statuses and skip reasons, replaying a DLQ via the management UI ("Move messages" from `objects.processing.<p>.dlq` to `objects.processing.<p>`), `WORKER_RETRY_DELAYS` (must match between API and worker), and the `docker compose down -v` reset.
- [ ] **Step 7: Commit** `feat(worker): add deduplication phase`.
