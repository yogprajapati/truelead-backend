package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// RefreshToken is a server-side record of one issued refresh token,
// identified only by a hash of the raw token value (the raw value itself
// only ever lives in the HttpOnly cookie, never in the database).
//
// RevokedAt is set both on an explicit logout and on rotation (a
// successful /refresh issues a new token and revokes this one).
// ReplacedByHash is only set in the rotation case, distinguishing "this
// token was consumed to mint a newer one" from "this session was logged
// out" — but reuse detection only needs to know RevokedAt is non-nil:
// presenting a token that has already been revoked for any reason is
// treated as potential theft.
type RefreshToken struct {
	ID             bson.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	UserID         bson.ObjectID `bson:"user_id" json:"user_id"`
	TokenHash      string        `bson:"token_hash" json:"-"`
	ExpiresAt      time.Time     `bson:"expires_at" json:"expires_at"`
	RevokedAt      *time.Time    `bson:"revoked_at,omitempty" json:"revoked_at,omitempty"`
	ReplacedByHash string        `bson:"replaced_by_hash,omitempty" json:"-"`
	CreatedAt      time.Time     `bson:"created_at" json:"created_at"`
}
