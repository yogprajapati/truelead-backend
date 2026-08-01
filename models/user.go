package models

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// User is an account holder for the auth system. PasswordHash is never
// serialized to JSON — it must only ever leave this process as a bcrypt
// hash inside MongoDB, never in an API response.
type User struct {
	ID              bson.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	Name            string        `bson:"name" json:"name"`
	Email           string        `bson:"email" json:"email"`
	PasswordHash    string        `bson:"password_hash" json:"-"`
	Sector          string        `bson:"sector" json:"sector"`
	SubSector       string        `bson:"sub_sector" json:"sub_sector"`
	CompanyOverview string        `bson:"company_overview" json:"company_overview"`
	Website         string        `bson:"website" json:"website"`
	CreatedAt       time.Time     `bson:"created_at" json:"created_at"`
	UpdatedAt       time.Time     `bson:"updated_at" json:"updated_at"`

	// FailedLoginAttempts and LoginWindowStartedAt implement a per-account
	// fixed-window login lockout (see services.RecordLoginFailure and
	// services.ResetLoginFailures). They live on the user document itself
	// rather than a separate collection, by design, so the lockout
	// survives backend restarts and works across multiple instances.
	// Internal bookkeeping only — never serialized to any API response.
	FailedLoginAttempts  int        `bson:"failed_login_attempts,omitempty" json:"-"`
	LoginWindowStartedAt *time.Time `bson:"login_window_started_at,omitempty" json:"-"`
}
