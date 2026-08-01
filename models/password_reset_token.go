package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// PasswordResetToken is a server-side record of one issued password-reset
// token, identified only by a hash of the raw token value — the raw value
// itself only ever appears in the emailed reset link, never in the
// database. Modeled directly on RefreshToken (models/refresh_token.go).
//
// UsedAt is the single-use marker: nil means still valid, non-nil means
// consumed (either by a successful reset, or invalidated because a newer
// token was issued for the same user — see
// MongoRepo.InvalidatePriorTokensForUser). Unlike RefreshToken, this model
// intentionally does not allow several simultaneous valid tokens per user:
// password reset is a single-use, security-sensitive action, not a
// multi-device convenience feature.
type PasswordResetToken struct {
	ID        bson.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	UserID    bson.ObjectID `bson:"user_id" json:"user_id"`
	TokenHash string        `bson:"token_hash" json:"-"`
	ExpiresAt time.Time     `bson:"expires_at" json:"expires_at"`
	UsedAt    *time.Time    `bson:"used_at,omitempty" json:"used_at,omitempty"`
	CreatedAt time.Time     `bson:"created_at" json:"created_at"`
}
