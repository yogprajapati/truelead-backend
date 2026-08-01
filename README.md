# Sales Agentic System

Multi-agent Go backend that enriches sales leads (from an uploaded CSV/Excel
sheet) with public research and GST-linked financial data, then drafts a
personalized outreach recommendation and email for human review.

See [PROJECT_PLAN.md](PROJECT_PLAN.md) for architecture decisions, phase
history, and known limitations.

## Prerequisites

- Go 1.26+
- A running MongoDB instance (local or Atlas)
- An Azure OpenAI resource with two chat-completion deployments (can be the
  same deployment for both — see `AZURE_OPENAI_DEPLOYMENT_MINI`/`_GPT4O` below)
- A [SerpApi](https://serpapi.com/manage-api-key) API key (free tier: 250
  searches/month)

## Setup

1. Copy `.env.example` to `.env` and fill in real values:
   ```
   cp .env.example .env
   ```
2. Required variables (the app fails fast at startup listing anything missing):
   - `MONGO_URI`
   - `AZURE_OPENAI_ENDPOINT`, `AZURE_OPENAI_API_KEY`, `AZURE_OPENAI_DEPLOYMENT_MINI`, `AZURE_OPENAI_DEPLOYMENT_GPT4O`
   - `SERPAPI_API_KEY`
   - `OUR_COMPANY_PROFILE` — a short description of **your own company's**
     business (industry, services offered). This is not required to start
     the server, but Agent 4 (recommendations/email draft) will produce
     generic, untargeted output if it's left blank, since it has no idea
     what your company actually does.
3. Everything else has a sane default (see `.env.example`).

## Running the server

```
go build -o sales-agentic.exe .
./sales-agentic.exe
```

Or without building a binary first:
```
go run .
```

Logs (Mongo connection, Azure/graph startup checks, Gin request logs) print
directly to the terminal — there is no file-based logging in the
application itself. If you want to capture logs to a file for later
review, redirect the process's own output yourself (e.g.
`./sales-agentic.exe > mylog.txt 2>&1`); this is a shell-level choice, not
something the app does automatically.

The server listens on `:8080` by default (`SERVER_PORT`). Stop it with
Ctrl+C — it drains in-flight HTTP requests, waits for any in-flight
enrichment goroutines, then closes the Mongo connection before exiting.

## Manual end-to-end test

A sample lead sheet with **real** company data is at
`testdata/sample_leads.csv` (3 real Ahmedabad-based IT companies, with real
websites and GST numbers). Using it end-to-end costs a few SerpApi queries
and a handful of Azure OpenAI calls — cheap, but not free, so don't loop
this in CI.

```bash
# 1. Upload the sample sheet
curl -s -X POST http://localhost:8080/api/v1/batches/upload \
  -F "file=@testdata/sample_leads.csv"
# → {"batch_id":"<BATCH_ID>","total_leads":3,"duplicate_count":0,"warnings":null}

# 2. Kick off enrichment for the whole batch (runs in the background)
curl -s -X POST http://localhost:8080/api/v1/batches/<BATCH_ID>/start
# → {"batch_id":"<BATCH_ID>","lead_count":3,"status":"enriching"}

# 3. Find the individual lead IDs (no "list leads" endpoint exists yet —
#    query Mongo directly, or note the IDs Mongo assigns during step 1
#    if you're watching writes some other way)
mongosh "$MONGO_URI" --eval '
  db.getSiblingDB("sales_agentic").leads.find(
    {batch_id: ObjectId("<BATCH_ID>")}, {company_name:1}
  ).forEach(l => print(l._id + " | " + l.company_name))
'

# 4. Poll status until stage is "awaiting_review" (each lead takes roughly
#    30-90 seconds: real web scraping + real SerpApi searches + 4 LLM calls)
curl -s http://localhost:8080/api/v1/leads/<LEAD_ID>/status
# → {"lead_id":"...","status":"reported","run_status":"succeeded","stage":"awaiting_review"}
# (a failure looks like: "run_status":"failed" with an "error" field explaining why)

# 5. Read the generated report
curl -s http://localhost:8080/api/v1/leads/<LEAD_ID>/report

# 6. Approve or reject it (this is the human-in-the-loop gate — it's a
#    plain Mongo status update, not a paused/resumed graph run)
curl -s -X POST http://localhost:8080/api/v1/leads/<LEAD_ID>/review \
  -H "Content-Type: application/json" \
  -d '{"action":"approve"}'
# to edit the email draft while approving:
#  -d '{"action":"approve","edited_email_draft":"..."}'
```

### What "success" actually looks like

A `run_status: succeeded` response means the graph completed without a hard
error — it does **not** by itself prove the research/financial data is
accurate. Worth spot-checking, especially the first time you run this
against a new Azure deployment or after touching `llm/azure_client.go`:

- `research_data.summary` (Mongo) should read like a real, specific summary
  of the company, with real source URLs — not a generic non-answer like
  "please provide the company name."
- `financial_data.legal_name`/`address` should roughly match what you'd
  find by searching the GST number yourself.
- `reports.recommendations`/`email_draft` should reference specifics from
  the research, not generic filler, and should be signed with **your**
  company's name from `OUR_COMPANY_PROFILE`.

If any of those look generic/wrong, check `financial_data.summary` and
`research_data.summary` for embedded `{"error": "..."}` JSON — that means a
tool call failed (e.g., an invalid SerpApi key) and the pipeline degraded
gracefully instead of crashing, but the data isn't real.

## Tests

```
go test ./...
```

Most tests are pure unit tests (no external dependencies). Two files skip
themselves automatically if there's no real MongoDB reachable:
`services/mongo_repo_enrichment_test.go` connects to `MONGO_URI` (loaded
from `.env`) and writes to a `sales_agentic_test` database — safe to run
repeatedly, and separate from your real `sales_agentic` data.
