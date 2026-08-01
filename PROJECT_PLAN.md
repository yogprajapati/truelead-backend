# Sales Agentic System — Project Plan & Progress

Single tracking document for this project. Replaces the original four standalone
phase prompts, which were written before some of the research below happened.

## Key Decisions (read before touching agent/tool/graph code)

- **No standalone `azopenai` client.** Azure OpenAI chat completions go through
  the official OpenAI Go SDK (`github.com/openai/openai-go/v3`) configured via
  its `azure` subpackage (`azure.WithEndpoint` + `azure.WithAPIKey`), not a
  dedicated Azure-only client.
- **ADK-Go 2.0's `model.LLM` interface is Gemini-shaped** (`genai.Content`/`Part`),
  not OpenAI-shaped. `llm/azure_client.go` is a real translation adapter, not a
  thin wrapper. No built-in OpenAI/Azure model ships with ADK.
- **No dedicated free GST verification API exists.** gstincheck.co.in was
  evaluated and rejected (hard 20-request lifetime cap on its free tier).
- **Google Custom Search and Brave Search both dropped their free tiers in 2026**
  (Google JSON API: now $5/1000 queries; Brave: free tier replaced by a
  $5/month credit requiring a card + public attribution). Neither is free.
  Decision: **use SerpApi** (serpapi.com — $0 for 250 searches/month, paid
  beyond that), explicitly overriding the original "no paid APIs" constraint.
  A Mongo-backed cache (`search_cache` collection) avoids burning quota on
  repeat lookups for the same company/GSTIN.
- **GST data source**: no dedicated API — `tools/gst_tool.go` composes the
  shared SerpApi search tool with an LLM extraction call (gpt-4o-mini) against
  public aggregator snippets (Tofler, Zauba Corp, MCA), falling back to
  "data unavailable" on no confident match.
- **HITL / review durability**: skip building a custom Mongo-backed
  `session.Service`. ADK's built-in in-memory session handles live graph
  execution; `MongoRepo` stays the durable source of truth for lead/report
  status. Also: **skip ADK's native `ResumeOrRequestInput` pause/resume**
  entirely — it works, but only for pauses as long as the process stays alive,
  and a human reviewing a sales email can reasonably take hours or days. The
  graph runs start-to-finish per lead and terminates naturally; "pending
  review" is purely a `Report.ReviewStatus` field in Mongo, and the review
  endpoint is a plain CRUD update outside the graph/runner.
- **`workflow.JoinNode` fan-in contract** (confirmed via `go doc`, not assumed):
  delivers each predecessor's output as `map[string]any` keyed by node name,
  passed directly as the next node's typed input — not via session-state key
  lookups. The merge node consumes that map directly.

## Phase 1 — Foundation ✅ Done

- [x] `go.mod` — ADK-Go 2.0, openai-go/v3, mongo-driver/v2, gin, excelize/v2, godotenv
- [x] `config/config.go` — env-based config, aggregated missing-var errors
- [x] `models/lead.go`, `batch.go`, `report.go` — Lead/Batch live; Report/ResearchData/FinancialData stubbed
- [x] `services/mongo_repo.go` — connection, indexes, Batch/Lead CRUD
- [x] `llm/azure_client.go` — Azure OpenAI ↔ ADK `model.LLM` adapter
- [x] `services/file_service.go` — Excel/CSV parsing, dedup, warnings
- [x] `handlers/api.go` — `GET /healthz`, `POST /api/v1/batches/upload`
- [x] `main.go` — wired end-to-end, graceful shutdown
- [x] git repo, `.gitignore`, `.env.example`

## Phase 2 — Tools, Scraper, Agents ✅ Done (not yet wired to any runtime path — see note)

- [x] `config/config.go` — add `SerpApi{APIKey, CacheTTL}`, `Scraper{RequestTimeout, UserAgent, RequestDelay}`
- [x] `go.mod` — add `github.com/gocolly/colly/v2`, `github.com/PuerkitoBio/goquery`
- [x] `services/mongo_repo.go` — add `search_cache` collection + `GetCachedSearch`/`PutCachedSearch`/`EnsureSearchCacheTTL`
- [x] `tools/search_tool.go` — SerpApi client + Mongo cache + ADK `web_search` tool
- [x] `tools/gst_tool.go` — search + LLM extraction → ADK `gst_lookup` tool
- [x] `scraper/research_scraper.go` — Colly + GoQuery, domain-restricted to lead's own site → ADK `scrape_company_site` tool
- [x] `workflow/agents.go` — ResearchAgent, FinancialAgent, ReportAgent, RecommendationAgent

**Note**: these files build and vet clean, but nothing in `main.go` or `handlers/api.go`
calls them yet — there's no runtime path to exercise search/GST/scrape/agents end-to-end
until Phase 3 (graph) and Phase 4 (API endpoints) wire them in.

**Verification performed** (2026-07-05): added real unit tests (`scraper/research_scraper_test.go`,
`tools/search_tool_test.go`, `tools/gst_tool_test.go`) using `httptest` and table-driven cases,
not just build checks. Found and fixed 3 real bugs in `research_scraper.go` this surfaced:
1. Bare domains without a scheme (e.g. `"example.com"`, extremely common in spreadsheet data)
   failed to parse and always errored — fixed via `normalizeWebsiteURL` defaulting to `https://`.
2. `colly.AllowedDomains` was passed the host *with* port, which Colly compares against the
   request host *without* port — every non-default-port site (and every test) was rejected as
   "Forbidden domain". Fixed with `parsed.Hostname()`.
3. When `/about` and `/about-us` both exist, the last one visited silently overwrote the first
   instead of the first match winning. Fixed with an explicit "first match wins" check.
4. (Found via testing, not a pre-existing bug) added a guard against SPA/catch-all servers that
   return identical HTTP 200 content for every path instead of a real 404 — without it, such
   sites would have their homepage text mislabeled as distinct "about"/"contact" content.

`go build ./...`, `go vet ./...`, `gofmt -l .`, and `go test ./...` all clean as of this check.
Not yet tested against a live Mongo instance or real SerpApi/Azure calls (no runtime path exists
yet — see Phase 3/4).

## Phase 3 — Graph & Orchestration ✅ Done (runner/invocation deferred to Phase 4)

- [x] `models/report.go` — extend `FinancialData` with structured GST fields
- [x] `models/enrichment_run.go` — new `EnrichmentRun` model (fine-grained pipeline stage + lifecycle status)
- [x] `services/mongo_repo_enrichment.go` — research_data/financial_data/reports/enrichment_runs collections + CRUD (unique `lead_id` index on each — at most one doc per lead, re-runs overwrite)
- [x] `workflow/nodes.go` — `mergeNode` (reads the JoinNode's fan-in map directly), `persistNode` (reads earlier agents' outputs via session state, writes all 4 documents + updates Lead/EnrichmentRun)
- [x] `workflow/graph.go` — full graph: fan-out → join → merge → report → recommendation → persist, with `DefaultRetryConfig()` on the two parallel agent nodes
- [x] `workflow/agents.go` — `RecommendationAgent` instruction tightened to a fixed `RECOMMENDATIONS:`/`EMAIL:` delimiter format for reliable parsing (discovered mid-Phase-3 that free-form splitting would be fragile)
- [x] `main.go` — `buildEnrichmentGraph` wires tools → agents → graph at startup (fail-fast, same pattern as Mongo/Azure). `runner.New`/`runner.Run` deferred to Phase 4, since nothing calls them until the API endpoints exist — constructing an unused runner now would be dead code.

**Verification performed**: added `workflow/nodes_test.go` (table-driven, pure-function tests for
the recommendation-splitting and GST-JSON-parsing logic, including the malformed-JSON fallback
path). Also ran the actual binary (not just `go build`) against the user's real MongoDB and Azure
credentials — confirmed Mongo connects, all 5 new indexes (4 unique `lead_id` indexes + the
search-cache TTL index) create without error, and critically, **`workflowagent.New` accepts the
graph's edge topology** (fan-out/join/chain) with no `ErrNodesNotReachable`/`ErrUnsupportedFanIn`/etc.
— something `go build` cannot catch, since graph validation happens at runtime construction.
`go build ./...`, `go vet ./...`, `gofmt -l .`, `go test ./...` all clean.

**Still unverified**: no lead has actually been run through the graph end-to-end yet (no
`runner.Run` call exists until Phase 4's `POST /batches/:id/start`), so the agents' tool-calling
behavior, the merge/persist data shape, and the SerpApi/scraper calls are all unexercised at
runtime — verified individually (via tests) and by construction, not by a live pipeline run.

**Second verification pass** (2026-07-05, requested explicitly before moving to Phase 4): re-read
ADK's actual source (not just `go doc` summaries) for the three assumptions `nodes.go`/`graph.go`
depend on most heavily, since a wrong assumption here would silently corrupt data rather than error:
1. Confirmed `AgentNode`'s `Name()` is exactly the wrapped agent's `Name()` — so `mergeNode`'s
   `input["research_agent"]`/`input["financial_agent"]` map keys are correct.
2. Confirmed (in `scheduler.go`) the `JoinNode` fan-in map is built as `aggregated[edge.From.Name()] = ns.Output`
   — matches assumption #1, no key mismatch.
3. Confirmed (in `session/inmemory.go`) that `OutputKey` state (`research_output`, `financial_output`,
   `report_body`) is stored on one flat, session-wide map — **not** branch-scoped — so `persistNode`
   reading these back via `ctx.State().Get(...)` several nodes downstream of the parallel branches
   is architecturally sound, not a race or visibility bug.

Also found and fixed one real bug: **`UpsertEnrichmentRun` used `ReplaceOne`**, which would have
silently reset `StartedAt` to "now" every time the run record was updated (e.g. once Phase 4 writes
an initial "running" record before `persistNode`'s final "succeeded" write). Fixed with an atomic
`UpdateOne` using `$set` (stage/status/error/updated_at) + `$setOnInsert` (lead_id/batch_id/started_at).
Verified against the live database, not just re-read: added `services/mongo_repo_enrichment_test.go`
(skips if `MONGO_URI` unset) proving (a) upserting the same lead twice keeps exactly one document,
(b) `UpdateReportReviewStatus` correctly updates both fields, and (c) `StartedAt` is now provably
preserved across repeated upserts while `Stage`/`Status` correctly advance.

Also surfaced a correction to carry into Phase 4: `runner.Runner.Run`'s real signature is
`Run(ctx, userID, sessionID string, msg *genai.Content, cfg agent.RunConfig, opts ...RunOption)` —
it takes an additional `cfg agent.RunConfig` parameter that an earlier `go doc` summary omitted.
Not a Phase 3 bug (nothing calls it yet), but would have been a compile error in Phase 4 if not
caught now.

## Phase 4 — API, Polish, Testing ✅ Done

- [x] `config/config.go` — `MaxConcurrentEnrichments` (default 5)
- [x] `workflow/enrichment_service.go` — bounded worker pool for background enrichment (placed in
      `workflow`, not `services`, per this project's own stated boundary: "business/orchestration
      logic lives in workflow/handlers")
- [x] `handlers/api.go` / `handlers/enrichment.go` — `POST /batches/:id/start`, `GET /leads/:id/status`,
      `GET /leads/:id/report`, `POST /leads/:id/review`
- [x] `main.go` — wire `EnrichmentService`, extend graceful shutdown (drain HTTP → stop enrichment → close Mongo)
- [x] `testdata/sample_leads.csv` — **real** data (not fictitious): Technowire Data Science Limited,
      Gujarat Infotech Limited, Budventure Technologies Private Limited — real Ahmedabad IT companies,
      real websites (verified via search), real GST numbers (user-provided), real LinkedIn/Facebook URLs
- [x] Manual end-to-end test pass — genuinely run live, repeatedly, against real Mongo/Azure/SerpApi

### Critical bugs found via live end-to-end testing (not caught by any unit test or code review)

Fake/dummy test data would not have caught any of these — they only surfaced because the pipeline
was run against real companies with real websites and real GST numbers, exactly as requested.

1. **Tool calling never worked at all, for any agent, ever.** `llm/azure_client.go`'s `GenerateContent`
   never forwarded `req.Config.Tools` to the Azure OpenAI API — no agent could actually invoke any
   tool. Symptom: the Financial Agent's raw output literally contained model reasoning text ("Need
   call tool? No tool listed...") followed by `{"error":"gst_lookup tool is not available in this
   environment"}`, and the Research Agent fabricated plausible-but-hallucinated source URLs
   (`tridhyatech.com`, a Crunchbase page, etc.) it could not have discovered without a real search.
   Every prior "successful" run (Phase 3's topology check, the first Phase 4 runs) produced
   plausible-*sounding* reports built entirely on hallucination, not real tool-grounded data.
   **Fixed**: rewrote `llm/azure_client.go` to convert `genai.FunctionDeclaration`s to OpenAI tool
   params, translate `FunctionCall`/`FunctionResponse` parts to/from OpenAI's assistant/tool message
   shapes, and parse `tool_calls` back into `genai.Content`. Locked in with 7 new unit tests in
   `llm/azure_client_test.go`, then re-verified live.
2. **`scrape_company_site`'s parameter name mismatch.** The model consistently called it with
   `{"website": "..."}` while our schema (from the Go struct's JSON tag) required `{"website_url":
   "..."}`, failing ADK's strict argument validation on every single call, and derailing the whole
   Research Agent into a generic non-answer instead of continuing with partial results. **Fixed** by
   renaming the JSON tag to `website` to match what models consistently expect, rather than fighting it.
3. **Invalid SerpApi key** (external, user's account — not a code bug, confirmed by reproducing the
   identical 401 via a raw `curl` bypassing our code entirely). User rotated the key.
4. **`OUR_COMPANY_PROFILE` was empty**, so Agent 4 had no idea what business "our company" is in,
   producing generic filler recommendations. Not a bug — a required piece of deployment
   configuration nobody had filled in yet. User set it; recommendations are now genuinely specific
   (e.g., correctly proposing AI-powered due-diligence workflows to a GST/MCA-data company, signed
   from the user's actual company name).

### Final verified state

All 3 real leads (Technowire Data Science Limited, Gujarat Infotech Limited, Budventure
Technologies Private Limited) processed successfully end-to-end: real Colly scrapes of their
actual websites, real SerpApi searches, real GST/legal-name/address extraction (cross-checked
against independently web-searched data — addresses and legal names matched), and a final
recommendation + email draft grounded in both the real research and the user's real company
profile. `go build`, `go vet`, `gofmt`, `go test ./...` all clean throughout.

## Post-Phase-4 Cleanup

- Removed dead code: `models.LeadStatusResearched` (never set anywhere) and
  `models.StageFinancial`/`StageReporting`/`StageRecommending` (defined but never set — the graph
  runs as one atomic call with no per-node progress hooks, so only `StageResearching` (start) and
  `StageAwaitingReview` (end) are ever actually used).
  Removed test-session artifacts: `sales-agentic.exe`, `server.log`, `upload_response.json`,
  `start_response.json`, the 5 test-upload CSVs under `uploads/`, and the corresponding MongoDB
  test documents (batches/leads/research_data/financial_data/reports/enrichment_runs/search_cache).
- Confirmed: application logging already goes straight to the terminal by default (Go's `log`
  package writes to stderr; `server.log` was only ever a shell redirect from manual testing, not
  application behavior) — no code change was needed here.
- Added `README.md` for setup and manual end-to-end testing instructions.

## Financial & Research Data Expansion

Researched what companies typically evaluate about a prospect (firmographics, credit/financial
health, compliance status, corporate structure) and found — via the live Phase 4 test data itself —
that real, valuable fields (revenue, company type, director names) were already present in SerpApi
search snippets we were fetching but never asking the LLM to extract.

**`FinancialData` gained**: `CompanyType`, `CIN`, `Industry`, `Turnover`, `EmployeeCount`, `Directors`,
plus `PAN` and `State` — the latter two derived **deterministically from the GSTIN's own structure**
(PAN = characters 3-12; State = the official GST state code table), not LLM-extracted, so they're
always accurate regardless of search/extraction success. `tools.GSTUnavailable` was exported so
`workflow` can filter it out when formatting text, instead of duplicating the sentinel literal.

**`ResearchData` gained**: `Industry`, `FoundedYear`, `EmployeeRange`, `Products`, `KeyPeople`,
`Headquarters`, `RecentNews`. The Research Agent's instruction now requires a structured JSON reply
(same pattern as the Financial Agent), parsed via `parseResearchData`/`parseResearchJSON` with a
graceful raw-text-plus-regex-URL fallback if the model doesn't comply.

**Bug found via live re-verification** (not caught by unit tests, since the type mismatch only
surfaces against real model output): the model returned `products`/`key_people` as **JSON arrays**
in one live run, but the Go struct declared them as plain strings — `json.Unmarshal` failed for the
*entire* surrounding object as a result, silently discarding every other field the model *did* find,
not just those two. Fixed with a `flexibleString` type (`UnmarshalJSON` accepts either a string or a
string array, joining arrays with ", "), rather than gambling on committing to one shape. Re-verified
live afterward: all research fields populated correctly, including `founded_year: "1995"` — which
now correctly matches independently-verified real incorporation data, resolving the earlier
GST-registration-date-vs-incorporation-date confusion.

`mergeNode` was also reworked to parse both agents' JSON into clean, labeled text for the Report
Agent (via `formatMergedSummary`/`writeField`, omitting empty/"data unavailable" fields) instead of
handing it raw JSON blobs.

## Financial Data Cross-Company Verification

User asked to re-test financial data extraction against a *different* company (Budventure
Technologies Private Limited, GSTIN `24AAHCB4689E1ZL`) to check reliability beyond the one company
already verified. This surfaced a real, reproducible bug (confirmed twice in a row before
diagnosing): `financial_agent` called `gst_lookup` with **empty arguments** (`{}`) instead of the
given company name/GSTIN. ADK's schema validator rejects the empty call, and on the follow-up turn
the model sometimes replies with plain text like *"Please provide the company name and GST number"*
— valid, error-free text (`finish_reason: stop`), so it never triggers node-level retry the way a
real error would (confirmed via temporary debug logging of the raw request/response — the same
empty-args pattern also happened for `research_agent`'s tools on its first attempt, but that agent
recovered via ADK's tool-calling retry loop before finishing; `financial_agent`'s single tool call
didn't get the same recovery chance).

**Fixed** by making `financial_agent`'s instruction (`workflow/agents.go`) explicit and directive:
call `gst_lookup` with `company_name`/`gst_number` set to the exact given values, never call with
empty/placeholder arguments, and never ask the user for information already provided — the same
"make the model's job unambiguous" lesson as the earlier `website`/`website_url` fix. Re-verified
live 3 consecutive times against Budventure: legal name, PAN (`AAHCB4689E`), State (`Gujarat`), CIN
(`U74999GJ2017PTC099304` — matching independently web-searched data), and company type all came
back correct and consistent every run.
