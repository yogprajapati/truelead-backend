package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/yogprajapati/truelead-backend/services"
)

// TaskTypeSendPasswordResetEmail is the Asynq task type name for
// dispatching one password-reset email.
const TaskTypeSendPasswordResetEmail = "mail:password_reset"

// sendResetEmailMaxRetry/sendResetEmailTimeout mirror enrichLeadMaxRetry/
// enrichLeadTimeout's precedent in task_queue.go: three attempts, Asynq's
// default exponential backoff between them (never overridden anywhere in
// this codebase), and a per-attempt bound so a hung SMTP connection can't
// tie up a worker slot indefinitely — SMTP handshakes are normally
// sub-second, so 20s gives real headroom without blocking the queue on a
// truly stuck connection.
const (
	sendResetEmailMaxRetry = 3
	sendResetEmailTimeout  = 20 * time.Second
)

// sendResetEmailPayload is the JSON body of a mail:password_reset task.
type sendResetEmailPayload struct {
	ToEmail   string `json:"to_email"`
	ResetLink string `json:"reset_link"`
}

// MailQueue is a thin Asynq producer/consumer for password-reset emails.
// It deliberately does not run its own asynq.Server/worker pool — its
// handler is registered onto the EnrichmentQueue's already-running
// Redis-backed server (see EnrichmentQueue.RegisterHandler, called from
// main.go before EnrichmentQueue.Start), so this feature doesn't require
// standing up a second worker pool for one lightweight task type. Sending
// email is fire-and-forget from the HTTP handler's perspective
// (handlers/auth.go's forgotPassword enqueues and returns immediately) —
// this is what keeps that endpoint's response time independent of SMTP
// latency, which matters for its anti-enumeration timing guarantee.
type MailQueue struct {
	client *asynq.Client
	mailer services.Mailer
}

// NewMailQueue builds a MailQueue around an existing Redis client and a
// Mailer implementation (see services.Mailer).
func NewMailQueue(rdb *redis.Client, mailer services.Mailer) *MailQueue {
	return &MailQueue{
		client: asynq.NewClientFromRedisClient(rdb),
		mailer: mailer,
	}
}

// EnqueueResetEmail queues one password-reset email for background
// delivery.
func (q *MailQueue) EnqueueResetEmail(toEmail, resetLink string) error {
	payload, err := json.Marshal(sendResetEmailPayload{ToEmail: toEmail, ResetLink: resetLink})
	if err != nil {
		return fmt.Errorf("marshal password reset email payload: %w", err)
	}
	task := asynq.NewTask(TaskTypeSendPasswordResetEmail, payload)
	if _, err := q.client.Enqueue(task, asynq.MaxRetry(sendResetEmailMaxRetry), asynq.Timeout(sendResetEmailTimeout)); err != nil {
		return fmt.Errorf("enqueue password reset email: %w", err)
	}
	return nil
}

// ProcessSendResetEmail is the Asynq handler for TaskTypeSendPasswordResetEmail.
// On final failure (all sendResetEmailMaxRetry attempts exhausted), this
// just logs — unlike lead enrichment there's no dead-letter collection for
// a failed email, since the user's own remedy is already self-service
// (request another reset link after the cooldown); a DLQ entry here would
// be tracking infrastructure with no consumer.
func (q *MailQueue) ProcessSendResetEmail(ctx context.Context, task *asynq.Task) error {
	var payload sendResetEmailPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return fmt.Errorf("unmarshal password reset email payload: %w", err)
	}

	subject := "Reset your TrueLead password"
	body := fmt.Sprintf(
		`<p>We received a request to reset your TrueLead password.</p>`+
			`<p><a href="%s">Click here to choose a new password</a>. This link expires soon and can only be used once.</p>`+
			`<p>If you didn't request this, you can safely ignore this email.</p>`,
		payload.ResetLink,
	)

	if err := q.mailer.Send(ctx, payload.ToEmail, subject, body); err != nil {
		return fmt.Errorf("send password reset email: %w", err)
	}
	return nil
}

// logFinalMailFailure is called by EnrichmentQueue's shared error handler
// once Asynq has no retries left for a mail task (see
// EnrichmentQueue.handleTaskError in task_queue.go, which dispatches here
// by task type rather than this package standing up its own ErrorHandler).
func logFinalMailFailure(taskType string, err error) {
	log.Printf("mail queue: %s exhausted retries: %v", taskType, err)
}
