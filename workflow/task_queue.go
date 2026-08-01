package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/services"
)

// TaskTypeEnrichLead is the Asynq task type name for one lead's
// enrichment-graph run.
const TaskTypeEnrichLead = "enrich:lead"

// enrichLeadMaxRetry bounds how many times a failing lead is retried
// before Asynq archives it and the ErrorHandler below moves it into the
// dead_letter_leads collection — this is the "3 consecutive faults"
// requirement, enforced by Asynq's own retry bookkeeping rather than a
// hand-rolled counter.
const enrichLeadMaxRetry = 3

// enrichLeadTimeout bounds how long a single lead's graph run may take
// before Asynq considers its worker dead and reclaims the task for retry.
// Left unset, Asynq defaults this to 30 minutes — harmless for a healthy
// run, but it means a crashed worker's in-flight task would sit
// unreclaimed for up to 30 minutes before another instance picks it back
// up. A real enrichment run (search + scrape + 4 LLM calls) normally
// finishes in well under a minute per lead, so a much shorter bound keeps
// crash recovery prompt without risking a false timeout on a slow-but-healthy run.
const enrichLeadTimeout = 5 * time.Minute

// enrichLeadPayload is the JSON body of an enrich:lead task. UserID and
// CompanyProfile travel with the task itself — not read from a global
// startup constant or re-fetched from Mongo mid-task — so each batch's
// recommendations are grounded in the uploading company's own profile
// even when multiple companies' batches are enqueued concurrently.
type enrichLeadPayload struct {
	Lead           models.Lead   `json:"lead"`
	UserID         bson.ObjectID `json:"user_id"`
	CompanyProfile string        `json:"company_profile"`
	// IsManualRetry marks a task enqueued by POST /leads/:id/retry rather
	// than the original batch upload. This lead's outcome was already
	// counted against its batch's CompletedCount/SucceededCount the first
	// time it ran out of attempts — processEnrichLead skips that counting
	// for a manual retry so it isn't double-counted (see IncrementBatchProgress).
	IsManualRetry bool `json:"is_manual_retry,omitempty"`
}

// EnrichmentQueue wraps Asynq's client (producer) and server (consumer),
// replacing the old in-process goroutine+semaphore pool in
// EnrichmentService: tasks persist in Redis, so a backend restart resumes
// in-flight batches instead of silently losing them, and retry/backoff is
// handled by Asynq itself.
type EnrichmentQueue struct {
	client  *asynq.Client
	server  *asynq.Server
	repo    *services.MongoRepo
	service *EnrichmentService
	broker  *EventBroker
	// extraHandlers holds task-type registrations from other producers
	// (e.g. MailQueue) that want to run on this queue's already-started
	// Redis-backed Asynq server instead of standing up their own worker
	// pool for one lightweight task type. Populated via RegisterHandler,
	// applied once in Start.
	extraHandlers map[string]func(context.Context, *asynq.Task) error
}

// NewEnrichmentQueue builds the queue around an existing Redis client and
// EnrichmentService (which supplies runOne, the task handler's body).
// broker is published to as each lead/batch finishes, so a connected SSE
// client (see handlers/events.go) hears about it immediately instead of
// polling. maxConcurrent <= 0 falls back to a sane default, mirroring the
// old worker-pool constructor's behavior.
func NewEnrichmentQueue(rdb *redis.Client, repo *services.MongoRepo, service *EnrichmentService, broker *EventBroker, maxConcurrent int) *EnrichmentQueue {
	if maxConcurrent <= 0 {
		maxConcurrent = 5
	}
	q := &EnrichmentQueue{
		client:        asynq.NewClientFromRedisClient(rdb),
		repo:          repo,
		service:       service,
		broker:        broker,
		extraHandlers: make(map[string]func(context.Context, *asynq.Task) error),
	}
	q.server = asynq.NewServerFromRedisClient(rdb, asynq.Config{
		Concurrency:  maxConcurrent,
		ErrorHandler: asynq.ErrorHandlerFunc(q.handleTaskError),
	})
	return q
}

// RegisterHandler adds another task type's handler to this queue's Asynq
// server — must be called before Start. Lets an unrelated producer (e.g.
// MailQueue) piggyback on the one Redis-backed worker pool this process
// already runs, instead of every feature standing up its own.
func (q *EnrichmentQueue) RegisterHandler(taskType string, fn func(context.Context, *asynq.Task) error) {
	q.extraHandlers[taskType] = fn
}

// Start begins processing enqueued tasks in the background (Asynq's
// Server.Start returns immediately, running workers on its own
// goroutines) — must be called once at startup before any enqueued task
// is expected to actually run.
func (q *EnrichmentQueue) Start() error {
	mux := asynq.NewServeMux()
	mux.HandleFunc(TaskTypeEnrichLead, q.processEnrichLead)
	for taskType, fn := range q.extraHandlers {
		mux.HandleFunc(taskType, fn)
	}
	if err := q.server.Start(mux); err != nil {
		return fmt.Errorf("start enrichment queue server: %w", err)
	}
	return nil
}

// Shutdown stops accepting new tasks and waits for in-flight ones to
// finish, bounded by Asynq's own Config.ShutdownTimeout.
func (q *EnrichmentQueue) Shutdown() {
	q.server.Shutdown()
}

// EnqueueBatch enqueues one task per lead. userID/companyProfile are the
// uploading user's identity and own company profile (see
// handlers/enrichment.go's startBatch), threaded through so
// RecommendationAgent's output reflects the real logged-in company rather
// than a global constant, and so a permanently-failed lead's dead-letter
// record can be traced back to its owner.
func (q *EnrichmentQueue) EnqueueBatch(leads []models.Lead, userID bson.ObjectID, companyProfile string) error {
	for _, lead := range leads {
		payload, err := json.Marshal(enrichLeadPayload{Lead: lead, UserID: userID, CompanyProfile: companyProfile})
		if err != nil {
			return fmt.Errorf("marshal enrich task payload for lead %s: %w", lead.ID.Hex(), err)
		}
		task := asynq.NewTask(TaskTypeEnrichLead, payload)
		if _, err := q.client.Enqueue(task, asynq.MaxRetry(enrichLeadMaxRetry), asynq.Timeout(enrichLeadTimeout)); err != nil {
			return fmt.Errorf("enqueue lead %s: %w", lead.ID.Hex(), err)
		}
	}
	return nil
}

// EnqueueRetry enqueues a single lead task for a user-initiated retry (see
// handlers/enrichment.go's retryLead), flagged so processEnrichLead skips
// re-counting it against its batch's progress — the caller
// (services.MongoRepo.RetryLead) has already atomically verified the lead
// was failed and under its manual retry cap before this is called.
func (q *EnrichmentQueue) EnqueueRetry(lead models.Lead, userID bson.ObjectID, companyProfile string) error {
	payload, err := json.Marshal(enrichLeadPayload{Lead: lead, UserID: userID, CompanyProfile: companyProfile, IsManualRetry: true})
	if err != nil {
		return fmt.Errorf("marshal retry task payload for lead %s: %w", lead.ID.Hex(), err)
	}
	task := asynq.NewTask(TaskTypeEnrichLead, payload)
	if _, err := q.client.Enqueue(task, asynq.MaxRetry(enrichLeadMaxRetry), asynq.Timeout(enrichLeadTimeout)); err != nil {
		return fmt.Errorf("enqueue retry for lead %s: %w", lead.ID.Hex(), err)
	}
	return nil
}

// processEnrichLead is the Asynq handler invoked once per lead task
// attempt — including retries, since Asynq re-invokes the same handler on
// each retry rather than a separate callback. It runs the lead through
// the graph, then — only once the outcome for this lead is truly final
// (success, or failure with no retries left) — atomically advances its
// batch's completion counters. This is the replacement for the old
// per-batch sync.WaitGroup, which lived only in process memory; whichever
// task happens to be the one that brings a batch's CompletedCount up to
// its TotalLeads (races resolved by Mongo's own atomic $inc, not
// application logic) finalizes the batch's Status.
func (q *EnrichmentQueue) processEnrichLead(ctx context.Context, task *asynq.Task) error {
	var payload enrichLeadPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return fmt.Errorf("unmarshal enrich task payload: %w", err)
	}

	runErr := q.service.runOne(ctx, payload.Lead, payload.CompanyProfile)

	// A failed attempt only counts against the batch — and only marks the
	// lead itself failed — once Asynq has no more retries left for it.
	// Otherwise a batch would be finalized (possibly as Failed), and the
	// lead shown as "Failed" in the UI, while it's actually still in
	// flight and about to succeed on retry. Undercounting is safe (it
	// just delays finalization); over-counting/marking early is not.
	if runErr != nil {
		retried, _ := asynq.GetRetryCount(ctx)
		maxRetry, _ := asynq.GetMaxRetry(ctx)
		final := retried >= maxRetry
		q.service.RecordFailedAttempt(ctx, payload.Lead, retried, runErr, final)
		if !final {
			return runErr
		}
	}

	leadStatus := "succeeded"
	if runErr != nil {
		leadStatus = "failed"
	}
	q.broker.Publish(payload.UserID.Hex(), Event{
		Type: EventTypeLeadComplete, BatchID: payload.Lead.BatchID.Hex(),
		LeadID: payload.Lead.ID.Hex(), Status: leadStatus,
	})

	// A manual retry's lead already counted against its batch's
	// CompletedCount/SucceededCount the first time it exhausted its
	// attempts — re-running IncrementBatchProgress here would double-count
	// it and could push CompletedCount past TotalLeads.
	if payload.IsManualRetry {
		return runErr
	}

	batch, progressErr := q.repo.IncrementBatchProgress(ctx, payload.Lead.BatchID, runErr == nil)
	if progressErr != nil {
		log.Printf("record batch progress for lead %s: %v", payload.Lead.ID.Hex(), progressErr)
	} else if batch.CompletedCount >= batch.TotalLeads {
		status := models.BatchStatusComplete
		if batch.SucceededCount == 0 {
			status = models.BatchStatusFailed
		}
		if err := q.repo.UpdateBatchStatus(ctx, batch.ID, status); err != nil {
			log.Printf("update batch %s status: %v", batch.ID.Hex(), err)
		}
		q.broker.Publish(payload.UserID.Hex(), Event{
			Type: EventTypeBatchComplete, BatchID: batch.ID.Hex(), Status: status,
		})
	}

	return runErr
}

// handleTaskError runs after every failed attempt of every task type on
// this server (not just the last one, and not just enrich:lead — see
// asynq.ErrorHandler's doc comment) — it only takes action once a task's
// retry budget is actually exhausted (retried >= maxRetry), matching
// Asynq's own documented idiom for detecting "this was the final attempt".
// Dispatches by task.Type() since different task types have different
// final-failure handling (enrich:lead gets a dead-letter record; other
// registered types, e.g. MailQueue's, get their own — see the default case).
func (q *EnrichmentQueue) handleTaskError(ctx context.Context, task *asynq.Task, err error) {
	retried, _ := asynq.GetRetryCount(ctx)
	maxRetry, _ := asynq.GetMaxRetry(ctx)
	if retried < maxRetry {
		return
	}

	switch task.Type() {
	case TaskTypeEnrichLead:
		var payload enrichLeadPayload
		if unmarshalErr := json.Unmarshal(task.Payload(), &payload); unmarshalErr != nil {
			log.Printf("dlq: failed to unmarshal exhausted task payload: %v", unmarshalErr)
			return
		}

		dlq := &models.DeadLetterLead{
			LeadID:        payload.Lead.ID,
			BatchID:       payload.Lead.BatchID,
			UserID:        payload.UserID,
			CompanyName:   payload.Lead.CompanyName,
			FailureReason: err.Error(),
			AttemptCount:  retried + 1,
			LastAttemptAt: time.Now().UTC(),
		}
		if insertErr := q.repo.InsertDeadLetterLead(ctx, dlq); insertErr != nil {
			log.Printf("dlq: failed to record dead-lettered lead %s: %v", payload.Lead.ID.Hex(), insertErr)
		}
	case TaskTypeSendPasswordResetEmail:
		logFinalMailFailure(task.Type(), err)
	default:
		log.Printf("exhausted retries for unrecognized task type %q: %v", task.Type(), err)
	}
}
