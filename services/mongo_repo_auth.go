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

// LoginMaxAttempts and LoginLockoutWindow configure the per-account login
// lockout (see RecordLoginFailure). The handler's lockout check must use
// these same values, so they live here as the single source of truth
// rather than being duplicated in the handlers package.
const (
	LoginMaxAttempts   = 5
	LoginLockoutWindow = 2 * time.Minute
)

// ErrEmailTaken is returned by CreateUser when the email's unique index
// rejects the insert. The caller (register handler) checks for this email
// via GetUserByEmail first, but that check-then-insert has an inherent
// race under concurrent registrations for the same email — the unique
// index is the actual source of truth, this error just lets the handler
// translate that race into the same 409 response as the normal case.
var ErrEmailTaken = errors.New("email already registered")

// CreateUser inserts a new user, stamping its generated ID and timestamps.
func (r *MongoRepo) CreateUser(ctx context.Context, user *models.User) error {
	if user.ID.IsZero() {
		user.ID = bson.NewObjectID()
	}
	now := time.Now().UTC()
	user.CreatedAt = now
	user.UpdatedAt = now

	_, err := r.users.InsertOne(ctx, user)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrEmailTaken
		}
		return fmt.Errorf("insert user: %w", err)
	}
	return nil
}

// GetUserByEmail fetches a user's full document by email, or (nil, nil) if
// none exists — a miss is not an error, callers decide what it means
// (register: email is free to use; login: invalid credentials). Login
// needs PasswordHash to verify against, so this intentionally loads the
// whole document rather than a projection — callers that only need to
// check existence should use UserExistsByEmail instead.
func (r *MongoRepo) GetUserByEmail(ctx context.Context, email string) (*models.User, error) {
	var user models.User
	err := r.users.FindOne(ctx, bson.D{{Key: "email", Value: email}}).Decode(&user)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("get user by email: %w", err)
	}
	return &user, nil
}

// UserExistsByEmail reports whether any user is registered with email,
// without loading a document into memory at all — used by registration's
// pre-check, which only needs a yes/no answer.
func (r *MongoRepo) UserExistsByEmail(ctx context.Context, email string) (bool, error) {
	count, err := r.users.CountDocuments(ctx,
		bson.D{{Key: "email", Value: email}},
		options.Count().SetLimit(1),
	)
	if err != nil {
		return false, fmt.Errorf("check user exists by email: %w", err)
	}
	return count > 0, nil
}

// GetUserByID fetches a user by ID. PasswordHash is excluded via
// projection: every caller of this method is already past token-based
// auth (never a password check), so the hash is never needed here — use
// GetUserByEmail for the login flow, which does need it.
func (r *MongoRepo) GetUserByID(ctx context.Context, id bson.ObjectID) (*models.User, error) {
	var user models.User
	opts := options.FindOne().SetProjection(bson.D{{Key: "password_hash", Value: 0}})
	err := r.users.FindOne(ctx, bson.D{{Key: "_id", Value: id}}, opts).Decode(&user)
	if err != nil {
		return nil, fmt.Errorf("get user by id: %w", err)
	}
	return &user, nil
}

// UpdateUserProfile updates a user's own company-profile fields — never
// Email or PasswordHash, which change through their own dedicated,
// re-verification-aware flows (not this one).
func (r *MongoRepo) UpdateUserProfile(ctx context.Context, id bson.ObjectID, name, sector, subSector, companyOverview, website string) error {
	_, err := r.users.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "name", Value: name},
			{Key: "sector", Value: sector},
			{Key: "sub_sector", Value: subSector},
			{Key: "company_overview", Value: companyOverview},
			{Key: "website", Value: website},
			{Key: "updated_at", Value: time.Now().UTC()},
		}}},
	)
	if err != nil {
		return fmt.Errorf("update user profile: %w", err)
	}
	return nil
}

// GetUserEmailByID fetches only a user's email by ID — used by the
// refresh flow, which needs nothing else (not name, sector, company
// profile, or password hash) to mint a new access token.
func (r *MongoRepo) GetUserEmailByID(ctx context.Context, id bson.ObjectID) (string, error) {
	var result struct {
		Email string `bson:"email"`
	}
	opts := options.FindOne().SetProjection(bson.D{{Key: "email", Value: 1}})
	err := r.users.FindOne(ctx, bson.D{{Key: "_id", Value: id}}, opts).Decode(&result)
	if err != nil {
		return "", fmt.Errorf("get user email by id: %w", err)
	}
	return result.Email, nil
}

// RecordLoginFailure atomically advances a user's login-lockout counters
// after a failed password check, using an aggregation-pipeline update so
// the read (current count/window) and the write happen as one atomic,
// server-side operation — safe under concurrent failed attempts against
// the same account, with no read-modify-write race in this process (or
// any other replica of this service).
//
// Fixed-window semantics:
//   - No prior window (first-ever failure; fields unset): start a window
//     now, count = 1.
//   - Prior window still active (started less than LoginLockoutWindow
//     ago): keep the window start, increment count.
//   - Prior window has already expired: start a fresh window now,
//     count = 1 — this failure does not inherit stale history.
func (r *MongoRepo) RecordLoginFailure(ctx context.Context, userID bson.ObjectID) error {
	now := time.Now().UTC()
	cutoff := now.Add(-LoginLockoutWindow)

	pipeline := mongo.Pipeline{
		// Stage 1: is the existing window missing or already expired, as
		// of "now"? Computed once so stage 2 doesn't repeat the
		// condition twice (and risk the two copies drifting apart).
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "_login_window_expired", Value: bson.D{
				{Key: "$or", Value: bson.A{
					bson.D{{Key: "$eq", Value: bson.A{
						bson.D{{Key: "$ifNull", Value: bson.A{"$login_window_started_at", nil}}},
						nil,
					}}},
					bson.D{{Key: "$lt", Value: bson.A{"$login_window_started_at", cutoff}}},
				}},
			}},
		}}},
		// Stage 2: apply the fixed-window counter rule.
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "login_window_started_at", Value: bson.D{
				{Key: "$cond", Value: bson.D{
					{Key: "if", Value: "$_login_window_expired"},
					{Key: "then", Value: now},
					{Key: "else", Value: "$login_window_started_at"},
				}},
			}},
			{Key: "failed_login_attempts", Value: bson.D{
				{Key: "$cond", Value: bson.D{
					{Key: "if", Value: "$_login_window_expired"},
					{Key: "then", Value: 1},
					{Key: "else", Value: bson.D{{Key: "$add", Value: bson.A{
						bson.D{{Key: "$ifNull", Value: bson.A{"$failed_login_attempts", 0}}},
						1,
					}}}},
				}},
			}},
		}}},
		// Stage 3: the scratch flag must never persist on the document.
		bson.D{{Key: "$unset", Value: bson.A{"_login_window_expired"}}},
	}

	if _, err := r.users.UpdateOne(ctx, bson.D{{Key: "_id", Value: userID}}, pipeline); err != nil {
		return fmt.Errorf("record login failure: %w", err)
	}
	return nil
}

// ResetLoginFailures clears a user's login-lockout counters after a
// successful login, so a prior string of mistyped-password failures
// doesn't linger against the account once the owner has proven identity.
// $unset on fields that don't currently exist is a harmless no-op, so
// this is safe to call unconditionally on every successful login.
func (r *MongoRepo) ResetLoginFailures(ctx context.Context, userID bson.ObjectID) error {
	update := bson.D{{Key: "$unset", Value: bson.D{
		{Key: "failed_login_attempts", Value: ""},
		{Key: "login_window_started_at", Value: ""},
	}}}
	if _, err := r.users.UpdateOne(ctx, bson.D{{Key: "_id", Value: userID}}, update); err != nil {
		return fmt.Errorf("reset login failures: %w", err)
	}
	return nil
}

// StoreRefreshToken inserts a new refresh token record.
func (r *MongoRepo) StoreRefreshToken(ctx context.Context, token *models.RefreshToken) error {
	if token.ID.IsZero() {
		token.ID = bson.NewObjectID()
	}
	token.CreatedAt = time.Now().UTC()

	_, err := r.refreshTokens.InsertOne(ctx, token)
	if err != nil {
		return fmt.Errorf("insert refresh token: %w", err)
	}
	return nil
}

// GetRefreshTokenByHash fetches a refresh token record by its hash, or
// (nil, nil) if none exists.
func (r *MongoRepo) GetRefreshTokenByHash(ctx context.Context, hash string) (*models.RefreshToken, error) {
	var token models.RefreshToken
	err := r.refreshTokens.FindOne(ctx, bson.D{{Key: "token_hash", Value: hash}}).Decode(&token)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("get refresh token by hash: %w", err)
	}
	return &token, nil
}

// RevokeRefreshToken marks a refresh token record as revoked. replacedByHash
// is non-empty only when this call is part of a rotation (a new token was
// just issued to replace this one) — a plain logout passes "".
func (r *MongoRepo) RevokeRefreshToken(ctx context.Context, id bson.ObjectID, replacedByHash string) error {
	update := bson.D{{Key: "revoked_at", Value: time.Now().UTC()}}
	if replacedByHash != "" {
		update = append(update, bson.E{Key: "replaced_by_hash", Value: replacedByHash})
	}

	_, err := r.refreshTokens.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: update}},
	)
	if err != nil {
		return fmt.Errorf("revoke refresh token: %w", err)
	}
	return nil
}

// RevokeAllForUser marks every currently-unrevoked refresh token for a user
// as revoked. Called when a rotated-out token is presented again — a sign
// the token was stolen — to kill every session for that user at once.
func (r *MongoRepo) RevokeAllForUser(ctx context.Context, userID bson.ObjectID) error {
	_, err := r.refreshTokens.UpdateMany(ctx,
		bson.D{
			{Key: "user_id", Value: userID},
			{Key: "revoked_at", Value: bson.D{{Key: "$exists", Value: false}}},
		},
		bson.D{{Key: "$set", Value: bson.D{{Key: "revoked_at", Value: time.Now().UTC()}}}},
	)
	if err != nil {
		return fmt.Errorf("revoke all refresh tokens for user: %w", err)
	}
	return nil
}
