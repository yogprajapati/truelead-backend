package services

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yogprajapati/truelead-backend/models"
)

// InsertDeadLetterLead records a lead that exhausted its enrichment retry
// budget (see workflow/task_queue.go's Asynq ErrorHandler), stamping its
// ID/CreatedAt.
func (r *MongoRepo) InsertDeadLetterLead(ctx context.Context, dlq *models.DeadLetterLead) error {
	if dlq.ID.IsZero() {
		dlq.ID = bson.NewObjectID()
	}
	dlq.CreatedAt = time.Now().UTC()

	_, err := r.deadLetterLeads.InsertOne(ctx, dlq)
	if err != nil {
		return fmt.Errorf("insert dead letter lead: %w", err)
	}
	return nil
}

// ListDeadLetterLeads returns dead-lettered leads for a batch, newest
// first — used for forensic inspection, not yet exposed via any handler
// in this phase.
func (r *MongoRepo) ListDeadLetterLeads(ctx context.Context, batchID bson.ObjectID) ([]models.DeadLetterLead, error) {
	cursor, err := r.deadLetterLeads.Find(ctx,
		bson.D{{Key: "batch_id", Value: batchID}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}),
	)
	if err != nil {
		return nil, fmt.Errorf("list dead letter leads: %w", err)
	}
	defer cursor.Close(ctx)

	var leads []models.DeadLetterLead
	if err := cursor.All(ctx, &leads); err != nil {
		return nil, fmt.Errorf("decode dead letter leads: %w", err)
	}
	return leads, nil
}
