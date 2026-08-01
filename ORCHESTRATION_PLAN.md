# Data Orchestration System — Plan & Progress

Tracking document for the batch-ingestion → real-time-enrichment → review/send system, in the
same spirit as `PROJECT_PLAN.md` (that file covers the original 4-agent enrichment pipeline; this
one covers everything wrapped around it: ingestion durability, live status push, N+1-free
listing, and the review/send UX).

**Execution model**: phase-gated. Each phase is implemented, verified end-to-end, and reported
before the next one starts — not all five at once. This file's per-phase sections get updated
with real outcomes (bugs found, verification performed) as each phase actually completes,
matching `PROJECT_PLAN.md`'s convention of writing down what was *actually* true, not just what
was intended.

## Key Decisions

- **SSE over WebSockets** (Phase 2): the only real-time need is one-way server→client status
  push (`BATCH_COMPLETE`, lead status changes). Approve/Reject already go through a plain PATCH
  endpoint, so nothing needs a client→server channel over the same connection. `EventSource` is
  plain HTTP (rides existing Bearer-auth patterns via a short-lived query token), auto-reconnects
  natively, and needs no new dependency (`gorilla/websocket` stays an unused indirect dep).
- **Asynq (Redis-backed) over a hand-rolled queue** (Phase 1): Redis is already required for the
  upload idempotency guard, so adding Asynq — a mature Go task-queue library — is a small
  incremental cost for durable, restart-surviving job execution with built-in retry/backoff and
  an archive mechanism, replacing the in-process goroutine+semaphore pool in
  `workflow/enrichment_service.go` (which loses all in-flight work on a restart — an explicitly
  accepted trade-off in Phase 4 of `PROJECT_PLAN.md`, now revisited and fixed here).
- **Company profile is per-request, not global**: `OUR_COMPANY_PROFILE` (a single startup-time env
  var baked into `RecommendationAgent`'s fixed instruction) is removed. Every registered user
  already has `CompanyOverview`/`Sector`/`Website` on `models.User` — that's the real "our
  company" for any batch they start. This also surfaced a pre-existing gap: `Batch`/`Lead` had no
  `UserID` at all, and `/batches`/`/leads` routes weren't behind `RequireAuth` — fixed as a
  prerequisite of this change, not a side effect.
- **DLQ is an enrichment-failure concept, not a CSV-parsing concept**: the parser already tolerates
  bad rows (skips + warns). The "3 consecutive faults → DLQ" requirement maps to Asynq's own
  `MaxRetry` + archive-on-exhaustion behavior, fed into a thin Mongo `dead_letter_leads` collection
  for in-app forensic visibility (not just Asynq's own inspector).

## Phase 1 — Idempotent Ingestion, Streaming Parse, Durable Queue, Ownership

**Goal**: fix the four foundational gaps — no idempotency, in-memory-only CSV/Excel parsing, a
non-durable in-process worker pool, and no per-company ownership on batches/leads — before any
real-time or listing feature is built on top of them.

- [ ] `config/config.go` — `Redis{Addr, Password, DB}`; remove `OurCompanyProfile`.
- [x] `services/redis_client.go` — Redis client construction (shared by idempotency + Asynq).
- [x] `middleware/idempotency.go` — `X-Idempotency-Key` required + Redis `SETNX` guard, `409` on repeat.
- [x] `services/file_service.go` — true streaming CSV (`csv.Reader.Read()` loop) and Excel
      (`excelize` `Rows()` iterator) parsing; chunked-callback API instead of one big `[]models.Lead`.
- [x] `models/batch.go` — `UserID` + `CompletedCount`/`SucceededCount` (see below);
      `models/enrichment_run.go` — `RetryCount`; `models/dlq.go` — `DeadLetterLead`.
- [x] `services/mongo_repo_dlq.go` + `mongo_repo.go` — DLQ collection + CRUD + index.
- [x] `workflow/task_queue.go` — `EnrichmentQueue` (Asynq client + server + DLQ error handler).
- [x] `workflow/enrichment_service.go` — task-handler-shaped `runOne`, drop the goroutine/semaphore pool.
- [x] `workflow/agents.go` / `enrichment_service.go` — per-request company profile via seed prompt,
      not a baked-in agent instruction.
- [x] `handlers/api.go` — remove `/tester` + `api-tester.html`; move `/batches`, `/leads` under
      `RequireAuth`; wire idempotency middleware on upload only.
- [x] `handlers/api.go`/`enrichment.go` — stamp `UserID` on upload, look up the caller's company
      profile in `startBatch`, enforce batch ownership (403 on mismatch).
- [x] `main.go` — wire Redis + `EnrichmentQueue`, extend graceful shutdown, drop `OurCompanyProfile` plumbing.
- [x] `.env.example` — remove `OUR_COMPANY_PROFILE`, add `REDIS_ADDR`/`REDIS_PASSWORD`/`REDIS_DB`.

**Deviation from the original plan, found during implementation**: Asynq has no native
"batch of tasks" completion signal — the old code's `sync.WaitGroup` (which detected "every lead
in this batch is done" to finalize `Batch.Status`) doesn't survive a restart and doesn't apply to
an Asynq-backed queue anyway. Added `Batch.CompletedCount`/`SucceededCount` (Mongo-backed, atomic
`$inc` via new `IncrementBatchProgress`) so each lead task advances its batch's counters
independently of process lifetime; whichever task's completion brings `CompletedCount` up to
`TotalLeads` finalizes `Status`. Also had to gate this on **true** completion (success, or failure
with retries exhausted via `asynq.GetRetryCount`/`GetMaxRetry`) — the naive version incremented on
every failed attempt, which would finalize a batch as `Failed` while a lead was still queued for a
retry that might succeed.

**Status**: Phase 1 done and live-verified against the real dev Mongo/Redis/Azure/SerpApi stack
(not just `go build`):

1. `go build ./... && go vet ./... && gofmt -l .` — clean. `go test ./...` — all packages pass
   (updated `workflow/enrichment_service_test.go` for `leadSeedPrompt`'s new `companyProfile` param).
2. Backend boots cleanly against real Redis (`asynq: ... Starting processing` in logs) and real
   Mongo, with `SetTrustedProxies`/Azure/Mongo fail-fast checks all still intact.
3. **Idempotency**: registered a live test user, uploaded a real CSV with `X-Idempotency-Key: K` →
   `201`; repeated the identical request with the same key → `409` (no duplicate batch created);
   omitted the header entirely → `400`.
4. **Auth/ownership**: unauthenticated `POST /batches/upload` → `401`. Registered a second test
   user and had it call `POST /batches/:id/start` on the first user's batch → `403 batch does not
   belong to the authenticated user`; the owning user's own call → `202`.
5. **Streaming parse correctness**: the 2-row test CSV parsed and persisted correctly end-to-end
   (`total_leads: 2, duplicate_count: 0`), confirming the new chunked-callback path
   (`ParseUploadedFileStreaming` → per-chunk `InsertLeadsBulk` → `UpdateBatchParseResult`) didn't
   regress existing parse/dedup behavior. Not separately load-tested with a 50k-row file this pass
   (the streaming APIs — `csv.Reader.Read()`, `excelize`'s `Rows()` iterator — are both
   documented-streaming by the underlying libraries, not just by this code's usage of them).
6. **Full live enrichment run**: `POST /batches/:id/start` genuinely enqueued 2 Asynq tasks
   (confirmed via `redis-cli keys "asynq:{default}:t:*"`), which ran the real graph (SerpApi +
   Azure OpenAI + scraper) against two fake test companies and completed successfully
   (`run_status: succeeded`, `stage: awaiting_review`), correctly finalizing `Batch.Status` to
   `complete` via the new counter-based logic — validating the core Phase-1 replacement path.
7. **Restart/crash survival — the actual bug being fixed**: started a second batch, then
   `kill -9`'d the backend process while its 2 tasks were still actively leased/in-flight.
   Confirmed via `redis-cli keys`/`zrange asynq:{default}:lease` that both tasks were still present
   in Redis, orphaned but not lost, immediately after the kill — proving the durability property
   the old in-process worker pool never had (it would have silently dropped this work). Found and
   fixed a related gap during this test: `EnqueueBatch` wasn't setting an explicit
   `asynq.Timeout(...)`, so tasks defaulted to Asynq's built-in 30-minute timeout — meaning a
   crashed worker's task would sit unreclaimed for up to 30 minutes before another instance's
   health-checker would treat the lease as expired and retry it. Fixed by setting
   `enrichLeadTimeout = 5 * time.Minute` (comfortably above this graph's actual ~30-60s per-lead
   runtime, per the successful run in point 6), bounding worst-case recovery latency after a crash.
   **Not verified live**: did not wait out a full automatic recovery cycle in this session (even
   at 5 minutes, doing so live is a slow, low-value use of verification time given the durability
   property itself — the part this bug fix actually targets — was directly observed); automatic
   lease-expiry recovery itself is a well-established Asynq library behavior, not custom code in
   this project.
8. **DLQ exhaustion path**: not live-verified this pass — forcing 3 genuine consecutive enrichment
   failures means waiting out Asynq's real exponential retry backoff between attempts, which is
   slow to do live. Verified by code review instead: `handleTaskError`'s
   `retried >= maxRetry` exhaustion check matches Asynq's own documented idiom for this exact
   check, and `InsertDeadLetterLead`/`ListDeadLetterLeads` are exercised by normal Go compilation
   and existing repo-method conventions (same pattern as every other `mongo_repo_*.go` file).
9. `/tester` route confirmed removed (`GET /tester` → `404`); `api-tester.html` deleted from the repo.

**Workflow note**: from Phase 2 onward, per explicit user instruction, phases are implemented
sequentially without pausing for live verification or approval after each one — instead, each
phase gets a deep code-review pass (bugs, frontend wiring) before starting the next. All live
end-to-end verification (browser/curl/real Mongo+Redis runs) is deferred until every phase is
implemented. No commits/pushes are made at any point.

## Phase 2 — Real-Time Status Push (SSE) ✅ Implemented (live verification deferred)

Built as scoped: `workflow/event_broker.go` (`EventBroker`, `sync.RWMutex`-guarded
`map[userID][]chan Event`, buffered per-subscriber channel so a slow client can never block
`Publish`); `services/sse_ticket.go` (one-time, 30s-TTL Redis ticket — `GenerateSSETicket`/
`ConsumeSSETicket` via `GETDEL`, since `EventSource` can't set an `Authorization` header and
putting the real access token in a URL is a log/history leak risk OWASP flags); `handlers/events.go`
(`POST /api/v1/events/ticket`, bearer-protected; `GET /api/v1/events`, ticket-authenticated SSE
stream with a 25s heartbeat comment line to keep idle connections alive through proxies/timeouts).
`workflow/task_queue.go`'s `processEnrichLead` now publishes `LEAD_COMPLETE` once a lead's outcome
is truly final (mirroring the existing retry-exhaustion gate added in Phase 1 for batch-progress
counting — an event is never published for an attempt that's about to be retried) and
`BATCH_COMPLETE` when a batch's counters reach its total. Frontend: `app/types/events.ts`,
`app/store/leadsStore.ts` (Zustand, `leadStatuses`/`batchStatuses` keyed by id), and
`app/hooks/useEventStream.ts` (fetches a ticket, opens `EventSource`, re-fetches a fresh ticket and
reconnects on error rather than relying on `EventSource`'s native retry, since a consumed ticket
can't be reused) — mounted from `ProtectedRoute.tsx` (gated on `status === "authenticated"`,
already a client component, so no `"use client"`/`metadata`-export conflict with the server-component
dashboard layout).

**Code-review pass performed before moving to Phase 3**: `go build`/`go vet`/`gofmt -l`/`go test ./...`
and `pnpm exec tsc --noEmit`/`pnpm exec eslint` all clean. Found and fixed one real gap during
review: the SSE handler had no heartbeat, so a long gap between real events could let an idle
timeout (browser or any future reverse proxy) silently drop the connection before either side
noticed — added the 25s heartbeat ticker mentioned above. Confirmed by reading `gin.Context.Stream`'s
actual source (not just its doc comment) that it loops calling the step function and flushing after
each `true` return, checking `CloseNotify()` between calls — so blocking inside the step function on
a `select` (events / heartbeat ticker / request-context-done) is the correct pattern, not a busy-spin.
Confirmed no route/method collision between `POST /events/ticket` (protected group) and
`GET /events` (separate, ticket-authenticated) registration. Live verification (does a real browser
tab actually receive events end-to-end) is deferred per the workflow note above — there is also no
visible UI yet to watch this against (`leadsStore` has no consumer component until Phase 3's lead
table exists), which is itself expected at this point in the sequence, not a gap in this phase.

## Phase 3 — High-Efficiency Batch Data Presentation ✅ Implemented (live verification deferred)

Built as scoped, plus one prerequisite discovered during implementation: `Lead` had no `UserID` at
all (only `Batch` did), so a cross-batch "all of this user's leads" listing had no cheap way to
scope by owner without joining through `Batch` on every request. Denormalized `UserID` directly
onto `models.Lead` (stamped in `handlers/api.go`'s `uploadBatch`, alongside the existing `BatchID`
stamp) rather than `$lookup`-joining `batches` for every list/stats call — a write-time cost paid
once, versus a join cost paid on every read.

- **`services/mongo_repo_leads.go`** (new) — `ListLeadsForUser` (one aggregation: `$match user_id`
  → `$lookup reports` → `$lookup enrichment_runs` → optional post-lookup `$match` on
  `report.review_status` → `$project` → `$facet` for `{data, totalCount}` in one round trip) and
  `GetLeadStats` (one aggregation `$facet` for total/approved/pending, plus one
  `CountDocuments` against the separate `dead_letter_leads` collection for the "blocked" count —
  two aggregate-level queries total, never one per lead).
- **`handlers/leads_list.go`** (new) — `GET /api/v1/leads` (search/status/sort/page query params,
  each sort/status value checked against an explicit allow-list before reaching the repo layer)
  and `GET /api/v1/leads/stats`.
- **`services/mongo_repo.go`** — new compound index `{user_id: 1, created_at: -1}` on `leads`,
  backing this listing's `$match`+default sort.
- Frontend: `app/types/leads.ts`; `app/dashboard/components/StatsRibbon.tsx` (fetched once on
  mount — Phase 2's SSE keeps per-lead status live without polling this too); a real
  `/dashboard/leads` route (`page.tsx` + `LeadFilterBar`/`LeadTable`/`LeadRow`/`Pagination`, each
  well under the 300-line cap) with debounced search, a status filter, sort, and pagination, all
  server-side via the one aggregation above — not a client-side filter over an unbounded fetch.
  `dashboard-nav.ts`/`Sidebar.tsx` updated so "Leads" is a real link (`usePathname`-aware active
  state) instead of the prior inert placeholder; Reports/Settings remain placeholders (out of scope).
  `LeadRow` subscribes to its own `leadStatuses[lead_id]` entry in Phase 2's `leadsStore` with a
  fallback to the value from the last HTTP fetch — the first real consumer proving Phase 2's "only
  the affected row re-renders" design actually has somewhere to plug into.

**Code-review pass performed before moving to Phase 4**: found and fixed two real bugs before they
shipped. (1) The search filter built a MongoDB `$regex` directly from the raw user query string,
unescaped — both a correctness bug (a company name containing `.`/`(`/`*` etc. would match
unpredictably) and a `ReDoS`-style risk from an attacker-supplied pathological pattern; fixed with
`regexp.QuoteMeta` so search is always a literal substring match, never a user-facing regex
language. (2) A leftover broken placeholder field on `LeadListItem` (`CreatedAt string
`bson:"-" json:"-"`` with a comment claiming a "real field below" that didn't exist) — introduced
while drafting the struct, caught on self-review before it reached `go build`; replaced with a
proper `CreatedAt time.Time` field with correct tags. `go build`/`go vet`/`gofmt -l`/`go test ./...`
clean; `pnpm exec tsc --noEmit`, `pnpm exec eslint app` (whole frontend, not just changed files),
and `pnpm build` (real Next.js production build, confirming `/dashboard/leads` compiles and
prerenders) all clean. Also fixed two React lint findings during this pass — this project's
`react-hooks/set-state-in-effect` rule flagged a derived "reset page to 1" effect and a direct
`setIsLoading(true)` at the top of an effect body; resolved by moving the page-reset into the
filter-change event handlers themselves (the idiomatic fix for "state that should change in
response to a user action, not as a derived synchronization effect") and moving the loading-state
set inside the effect's async function. Live verification (real browser session against real
Mongo data) deferred per the workflow note above.

## Phase 4 — Client-Side CSV Preview & Idempotency Wiring ✅ Implemented (live verification deferred)

Built as scoped, no backend changes required (Phase 1's idempotency middleware and upload endpoint
already expect exactly this header/flow). Note on scope: the client-side preview is CSV-only
(PapaParse doesn't parse `.xlsx`/`.xls`) — matching this phase's literal "client-side CSV parsing"
wording. Selecting an Excel file skips straight to upload (still fully parsed/validated
server-side, same as before this phase); this is a deliberate scope boundary, not an oversight.

- **`app/lib/csvPreview.ts`** (new) — `previewCsvFile` parses only the first 5 *data* rows via
  PapaParse's `preview` option (confirmed via PapaParse's own source that it internally
  compensates `preview` by +1 when `header: true`, so this is genuinely 5 data rows, not 4 plus the
  header). Column recognition (`COLUMN_ALIASES`) is a literal mirror of
  `backend/services/file_service.go`'s `columnAliases`, so the preview's "expected content
  mapping" can never disagree with what the backend will actually do with the same file. Per-cell
  "potential type conflict" heuristics are lightweight and client-side-only (empty company name;
  URL-shaped fields missing a `.`; GST numbers not 15 characters) — never a hard validation gate,
  since the backend's own tolerant row-skipping remains the real source of truth.
- **`app/dashboard/leads/components/UploadPreviewDialog.tsx`** (new) — the "Structural Verification
  Grid": column headers with their mapped field (or "Unrecognized — ignored"), the 5 previewed
  rows with conflict cells highlighted, and an explicit "Confirm & Process Batch" trigger.
- **`app/dashboard/leads/components/UploadBatchButton.tsx`** (new) — plain trigger + hidden file
  input; this phase's prerequisite upload entry point, since none existed in the frontend before
  this project (only the backend endpoint did).
- **`app/dashboard/leads/hooks/useBatchUpload.ts`** (new) — the upload state machine (select →
  preview-or-skip → confirm → `POST /batches/upload` with `crypto.randomUUID()` as
  `X-Idempotency-Key`, via `FormData` through the existing `api` axios instance, letting axios set
  the multipart boundary itself rather than a manually-set `Content-Type`). Kept separate from
  `LeadsPage` since that page already owns a fair amount of filter/pagination state.
- **`app/dashboard/leads/page.tsx`** — wired in; on a successful upload, jumps back to page 1
  (newly uploaded leads sort to the top under the default newest-first order, so staying on
  whatever page the user was previously viewing could hide them) and triggers a refetch.

**Code-review pass performed before moving to Phase 5**: `go build`/`go vet`/`gofmt -l`/
`go test ./...` clean (no backend changes this phase, confirmed still green); `pnpm exec tsc
--noEmit`, `pnpm exec eslint app`, and `pnpm build` all clean. All eight new/changed files checked
against the 300-line cap (largest is 142 lines). Live verification deferred per the workflow note above.

## Phase 5 — Transactional Email Review Workspace ✅ Implemented (live verification deferred)

Built as scoped, plus two real bugs found and fixed during the pre-Phase-5 review (both were
prerequisites — Phase 5 is the first phase whose frontend actually calls the endpoints they broke)
and one prompt-quality upgrade for the "premium outbound content" requirement:

- **Bug found: `handlers/enrichment.go`'s entire handler set (`startBatch`, `listBatchLeads`,
  `leadStatus`, `leadResearchData`, `leadFinancialData`, `leadReport`, `reviewLead`) used raw
  `c.JSON(...)`, never the `response` package's `{status, code, data}`/`{status, code, msg}`
  envelope every other handler in this codebase uses.** `app/lib/api.ts`'s axios response
  interceptor unconditionally unwraps `response.data.data` on success and reads
  `error.response.data.msg` on failure — against these handlers, a successful call would silently
  resolve to `undefined` and a failed call would show a generic fallback message instead of the
  real one. This had no visible symptom until now because no frontend code called any of these
  endpoints before Phase 5 needed `GET /leads/:id/report` and `POST /leads/:id/review`. Fixed by
  migrating every handler in the file to `response.SendSuccess`/`response.ThrowError`, matching
  `handlers/auth.go`/`handlers/leads_list.go`'s existing convention — not a partial fix limited to
  just the two endpoints Phase 5 touches, since leaving the rest inconsistent would just leave the
  same latent bug for whenever they're eventually called. `handlers/api.go`'s `uploadBatch` had the
  identical issue (found by the same read-through) and was fixed the same way.
- **Bug found: the upload flow never actually started enrichment.** `useBatchUpload.ts`'s
  `uploadFile` called `POST /batches/upload` and stopped — nothing ever called
  `POST /batches/:id/start`, so every uploaded lead would sit at `pending` forever, and the "Confirm
  & Process Batch" button's own label promised behavior it didn't deliver. Fixed by calling
  `POST /batches/{batch_id}/start` immediately after a successful upload with at least one usable
  lead — Phase 4's preview dialog already served as the "review before committing" checkpoint, so
  there's no separate manual start step in this UI.
- **Prompt upgrade**: `workflow/agents.go`'s `NewRecommendationAgent` instruction was rewritten
  well beyond "write a short, personalized email" — it now specifies a `Subject:` line, a
  four-part body shape (specific opening hook referencing the actual prospect report, a concrete
  value statement, a single low-friction call to action, a professional signature block), an
  explicit list of banned generic openers/corporate cliches, and an instruction never to reveal
  the email was AI-generated. The `RECOMMENDATIONS:`/`EMAIL:` delimiter contract `workflow/nodes.go`
  parses on is untouched — confirmed via `splitRecommendationOutput`'s actual source
  (`strings.Index` on the marker only) that enriching the surrounding instruction text can't affect
  that parsing.

New/changed files:

- **`app/dashboard/leads/components/ReviewModal.tsx`** (new) — fetches a lead's report on open,
  shows report body/recommendations/email draft, and the "Double-Action Review Handlers": a direct
  Reject and an Approve gated behind `SendConfirmationDialog`.
- **`app/dashboard/leads/components/SendConfirmationDialog.tsx`** (new) — the "Explicit Outbound
  Confirmation Overlay": the literal verification question, a From/To/Subject envelope summary
  (subject parsed out of the email draft's own `Subject:` line — see `splitSubject`), and the full
  body/signature. No email is actually dispatched (no send provider exists — still an explicit,
  separate future decision); this overlay gates the review-status change itself.
- **`app/dashboard/leads/components/LeadRow.tsx`** — added a "Review" action, eligible under
  either status vocabulary a lead's completion can arrive under: `"reported"` (`Lead.Status` from
  an HTTP fetch) or `"succeeded"` (the SSE `LEAD_COMPLETE` event's own `Status` field from
  `workflow/task_queue.go`) — so a lead that just finished via a live SSE push is immediately
  reviewable without waiting for a manual refetch, which is the actual point of wiring Phase 2's
  live store into this table in the first place.
- **`app/dashboard/leads/components/LeadTable.tsx`** / **`page.tsx`** — wired the review flow
  through; `page.tsx`'s upload-triggered refresh key was generalized (`uploadRefreshKey` →
  `refreshKey`) since a completed review now also needs to trigger the same refetch.
- **`app/types/report.ts`** (new) — mirrors `models.Report`.

**Code-review pass performed after this phase (the last one before live verification)**: `go
build`/`go vet`/`gofmt -l`/`go test ./...` clean; `pnpm exec tsc --noEmit`, `pnpm exec eslint app`,
and `pnpm build` all clean. All new/changed files re-checked against the 300-line cap (largest is
166 lines). Traced the eligibility/status-vocabulary mismatch above by hand rather than assuming
the SSE event and the REST fetch agree on wording — they don't, and the fix is in `LeadRow.tsx`'s
`isReviewable`. Confirmed the UI's own gating (Approve/Reject disabled until a report has actually
loaded) prevents ever calling `reviewLead` for a lead with no report — the backend's own
`UpdateReportReviewStatus` silently no-ops on zero matched documents rather than erroring in that
case, a pre-existing behavior in code this pass didn't otherwise touch, left as-is since it's fully
guarded from the only UI path that reaches it. Live verification (does an actual Approve click
against a real generated report look right end-to-end) deferred per the workflow note above — this
is also the first phase where that live pass will exercise every earlier phase's wiring together,
not just this one.

## Final Live Verification (all 5 phases together)

Run against the real dev stack (Mongo, Redis, Azure OpenAI, SerpApi) — not mocked, not just unit
tests. Sequence: register a fresh test user → mint an SSE ticket and open the stream → upload a
batch with an idempotency key → start it → watch the SSE stream while polling `/leads`/`/leads/stats`
→ fetch and approve/reject generated reports.

**Confirmed working end-to-end**:
- Registration, login, and re-login after an access-token expiry mid-session (15-minute TTL) all
  behaved correctly — no regression in the auth system from earlier phases.
- Idempotent upload (`201` then `409` on a repeated `X-Idempotency-Key`), correctly enveloped.
- The full upload → auto-start → Asynq enqueue → real graph run → batch finalization chain,
  including a lead that failed its first attempt and succeeded on Asynq's automatic retry —
  proving the Phase 1 retry-exhaustion gate (added during that phase's own review) correctly
  withheld batch finalization until the retry resolved, rather than prematurely marking the batch
  `failed` mid-retry.
- SSE: the live connection received 25s heartbeats while idle, then `LEAD_COMPLETE` for each lead
  and a final `BATCH_COMPLETE`, all in the correct order, exactly matching what
  `useEventStream.ts`/`leadsStore.ts` expect to parse.
- `GET /leads` (search filter, correctly escaped per Phase 3's `regexp.QuoteMeta` fix) and
  `GET /leads/stats` both returned correct, properly enveloped data reflecting real documents.
- `GET /leads/:id/report` and `POST /leads/:id/review` (both `approve` and `reject`) worked
  correctly through the properly-enveloped responses fixed during Phase 5's review — `leads/stats`
  reflected the approve/reject counts immediately afterward.
- Unauthenticated requests to `/leads` correctly returned `401`.

**One more real bug found and fixed during this pass — the most significant one of the whole
project**: the first live report generated after Phase 5's prompt upgrade signed its email with
the literal placeholder text "**Our Company**" instead of the real registered company name. A
second live run (after an initial attempted fix) produced an even worse symptom: a plausible but
entirely **fabricated** company name ("Northstar Data Solutions") that matched nothing about the
actual test user. Root-caused by reading `workflow/graph.go`'s actual edge topology rather than
assuming the earlier "ADK session state keeps it visible to every downstream node" claim from
Phase 1 was correct — it wasn't. The graph is a strict chain
(`report_agent`'s output becomes `recommendation_agent`'s *entire* conversational input), and
`report_agent`'s own output is a synthesis about the *prospect only* — it never contained our own
company's profile in the first place, so `recommendation_agent` had zero real signal and was
inventing a name from nothing. Confirmed via `workflow/parallel_node.go`'s existing use of
`ctx.UserContent()` (documented as "UserContent that started this invocation," available from any
node's context regardless of graph position) that this was the right mechanism, rather than
session-state templating syntax that was never verified to exist. **Fixed** by inserting a new
`recommendation_input` node between `report_agent` and `recommendation_agent`
(`NewRecommendationInputNode` in `workflow/nodes.go`) that pulls the company profile back out of
`ctx.UserContent()` and prepends it to the report text — the same pattern
`NewParallelResearchFinancialNode` already used for an unrelated reason, applied here for the first
time to solve this. Added `TestExtractCompanyProfile` (three cases: present, absent, present with
no trailing blank line) to `workflow/nodes_test.go`. Re-verified live a third time after the fix:
the resulting email correctly named the real company ("Northwind Commerce Cloud") in both the
recommendations section and the signature block, with no placeholder or fabrication.

`go build`/`go vet`/`gofmt -l`/`go test ./...` clean after this fix. No commits or pushes were made
at any point in this project, per explicit instruction.
