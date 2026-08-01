package services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yogprajapati/truelead-backend/models"
)

// StorePasswordResetToken inserts a new password-reset token record.
func (r *MongoRepo) StorePasswordResetToken(ctx context.Context, token *models.PasswordResetToken) error {
	if token.ID.IsZero() {
		token.ID = bson.NewObjectID()
	}
	token.CreatedAt = time.Now().UTC()

	_, err := r.passwordResetTokens.InsertOne(ctx, token)
	if err != nil {
		return fmt.Errorf("insert password reset token: %w", err)
	}
	return nil
}

// GetPasswordResetTokenByHash fetches a password-reset token record by its
// hash, or (nil, nil) if none exists. Used as a pre-check read purely for
// precise error messaging ("invalid" vs. "expired/used") — ConsumePasswordResetToken
// below is the actual atomic guard against a race between this read and
// the eventual consume.
func (r *MongoRepo) GetPasswordResetTokenByHash(ctx context.Context, hash string) (*models.PasswordResetToken, error) {
	var token models.PasswordResetToken
	err := r.passwordResetTokens.FindOne(ctx, bson.D{{Key: "token_hash", Value: hash}}).Decode(&token)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("get password reset token by hash: %w", err)
	}
	return &token, nil
}

// ConsumePasswordResetToken atomically marks a password-reset token as used,
// only if it's still unused and unexpired — a single Mongo operation, so
// two simultaneous submissions of the same valid token can only succeed
// once (the second finds no matching document, since the first's update
// already flipped used_at). Returns (nil, nil) if the token doesn't exist,
// is already used, or is expired — the caller has typically already done a
// GetPasswordResetTokenByHash pre-check to know which of those it is, for
// the client-facing message.
func (r *MongoRepo) ConsumePasswordResetToken(ctx context.Context, hash string) (*models.PasswordResetToken, error) {
	now := time.Now().UTC()
	var token models.PasswordResetToken
	err := r.passwordResetTokens.FindOneAndUpdate(ctx,
		bson.D{
			{Key: "token_hash", Value: hash},
			{Key: "used_at", Value: bson.D{{Key: "$exists", Value: false}}},
			{Key: "expires_at", Value: bson.D{{Key: "$gt", Value: now}}},
		},
		bson.D{{Key: "$set", Value: bson.D{{Key: "used_at", Value: now}}}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&token)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("consume password reset token: %w", err)
	}
	return &token, nil
}

// InvalidatePriorTokensForUser marks every currently-unused password-reset
// token for a user as used, in one bulk update (no loop) — called when
// issuing a fresh token, so only the latest reset link is ever valid.
// Unlike refresh tokens (which intentionally allow several concurrent
// valid ones for multi-device use), a password reset is a single-use,
// security-sensitive action: an old, still-unused link becoming invalid
// the moment a newer one is requested is the correct behavior here.
func (r *MongoRepo) InvalidatePriorTokensForUser(ctx context.Context, userID bson.ObjectID) error {
	_, err := r.passwordResetTokens.UpdateMany(ctx,
		bson.D{
			{Key: "user_id", Value: userID},
			{Key: "used_at", Value: bson.D{{Key: "$exists", Value: false}}},
		},
		bson.D{{Key: "$set", Value: bson.D{{Key: "used_at", Value: time.Now().UTC()}}}},
	)
	if err != nil {
		return fmt.Errorf("invalidate prior password reset tokens: %w", err)
	}
	return nil
}

// SetUserPassword overwrites a user's password hash — the only write
// resetPassword performs against the users collection. ctx should be a
// freshly-scoped context created after the (CPU-bound) bcrypt hash is
// already computed, not one that started counting down before it — see
// handlers/auth.go's resetPassword for why that ordering matters.
func (r *MongoRepo) SetUserPassword(ctx context.Context, userID bson.ObjectID, passwordHash string) error {
	_, err := r.users.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: userID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "password_hash", Value: passwordHash},
			{Key: "updated_at", Value: time.Now().UTC()},
		}}},
	)
	if err != nil {
		return fmt.Errorf("set user password: %w", err)
	}
	return nil
}
