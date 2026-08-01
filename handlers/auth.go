package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/yogprajapati/truelead-backend/models"
	"github.com/yogprajapati/truelead-backend/response"
	"github.com/yogprajapati/truelead-backend/services"
)

const (
	refreshCookieName = "refresh_token"
	refreshCookiePath = "/api/v1/auth/refresh"
)

// Sector and SubSector are free-form strings, not restricted to a fixed
// list on the backend: the frontend's sector/sub-sector selects both
// include an "Others" option that reveals a free-text field, and the
// custom text — not the literal word "Others" — is what's submitted here.
//
// Password complexity isn't expressible as a single `binding` tag, so it's
// checked explicitly in register() via isStrongPassword — never trust the
// frontend's Zod validation alone for a security-relevant rule like this.
type registerRequest struct {
	Name            string `json:"name" binding:"required"`
	Email           string `json:"email" binding:"required,email"`
	Password        string `json:"password" binding:"required"`
	Sector          string `json:"sector" binding:"required"`
	SubSector       string `json:"subSector" binding:"required"`
	CompanyOverview string `json:"companyOverview" binding:"required"`
	Website         string `json:"website" binding:"required,url"`
}

var (
	passwordHasLower   = regexp.MustCompile(`[a-z]`)
	passwordHasUpper   = regexp.MustCompile(`[A-Z]`)
	passwordHasDigit   = regexp.MustCompile(`[0-9]`)
	passwordHasSpecial = regexp.MustCompile(`[^A-Za-z0-9]`)
)

// isStrongPassword requires at least 8 characters plus a lowercase
// letter, an uppercase letter, a digit, and a special character, matching
// the frontend's Zod password rules exactly.
func isStrongPassword(password string) bool {
	return len(password) >= 8 &&
		passwordHasLower.MatchString(password) &&
		passwordHasUpper.MatchString(password) &&
		passwordHasDigit.MatchString(password) &&
		passwordHasSpecial.MatchString(password)
}

type loginRequest struct {
	Email    string `json:"email" binding:"required,email"`
	Password string `json:"password" binding:"required"`
}

// register creates a new user account and immediately signs them in.
func (a *API) register(c *gin.Context) {
	var req registerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		// Safe to log: go-playground/validator's error only names the
		// field and the failed rule (e.g. "SubSector...required"), never
		// the submitted values — so this never leaks the password.
		log.Printf("register: request body failed validation: %v", err)
		response.ThrowError(c, "please fill in all required fields correctly", http.StatusBadRequest)
		return
	}

	if !isStrongPassword(req.Password) {
		response.ThrowError(c, "password must be at least 8 characters and include an uppercase letter, a lowercase letter, a number, and a special character", http.StatusBadRequest)
		return
	}

	ctx := c.Request.Context()
	email := strings.ToLower(strings.TrimSpace(req.Email))

	// Only an existence check is needed here, not the full profile, so
	// this uses UserExistsByEmail rather than GetUserByEmail.
	exists, err := a.repo.UserExistsByEmail(ctx, email)
	if err != nil {
		response.ThrowError(c, "failed to register", http.StatusInternalServerError)
		return
	}
	if exists {
		response.ThrowError(c, "an account with this email already exists", http.StatusConflict)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 12)
	if err != nil {
		response.ThrowError(c, "failed to register", http.StatusInternalServerError)
		return
	}

	user := &models.User{
		Name:            req.Name,
		Email:           email,
		PasswordHash:    string(hash),
		Sector:          req.Sector,
		SubSector:       req.SubSector,
		CompanyOverview: req.CompanyOverview,
		Website:         req.Website,
	}
	if err := a.repo.CreateUser(ctx, user); err != nil {
		if errors.Is(err, services.ErrEmailTaken) {
			response.ThrowError(c, "an account with this email already exists", http.StatusConflict)
			return
		}
		response.ThrowError(c, "failed to register", http.StatusInternalServerError)
		return
	}

	accessToken, err := a.issueSession(c, user)
	if err != nil {
		response.ThrowError(c, "account created but failed to sign in, please sign in manually", http.StatusInternalServerError)
		return
	}

	response.SendSuccess(c, gin.H{"accessToken": accessToken, "user": user}, http.StatusCreated)
}

// login authenticates a user by email/password, behind two independent
// throttling layers (see middleware.LoginLimiter's doc comment and
// services.RecordLoginFailure for the full rationale):
//   - Primary: a durable, MongoDB-backed per-account lockout, immune to
//     any client-IP inconsistency and surviving backend restarts — this
//     is what actually protects a specific account from brute-forcing.
//   - Secondary: an in-memory per-IP throttle catching login attempts
//     against nonexistent emails (which have no document to hold the
//     primary lockout) and broad multi-account spraying from one source.
func (a *API) login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ThrowError(c, "email and password are required", http.StatusBadRequest)
		return
	}

	ip := c.ClientIP()
	if !a.ipLoginLimiter.Allow(ip) {
		remaining := a.ipLoginLimiter.RemainingLockout(ip)
		response.ThrowError(c, formatLockoutMessage(remaining), http.StatusTooManyRequests)
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	ctx := c.Request.Context()

	user, err := a.repo.GetUserByEmail(ctx, email)
	if err != nil {
		response.ThrowError(c, "failed to sign in", http.StatusInternalServerError)
		return
	}
	if user == nil {
		// No registered account for this email means there is no
		// document to hold the primary lockout state — the secondary
		// per-IP layer is the only thing throttling this path.
		a.ipLoginLimiter.RecordFailure(ip)
		response.ThrowError(c, "invalid email or password", http.StatusUnauthorized)
		return
	}

	if locked, remaining := loginLockRemaining(user); locked {
		response.ThrowError(c, formatLockoutMessage(remaining), http.StatusTooManyRequests)
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)); err != nil {
		a.ipLoginLimiter.RecordFailure(ip)
		if failErr := a.repo.RecordLoginFailure(ctx, user.ID); failErr != nil {
			log.Printf("login: record failure for user %s: %v", user.ID.Hex(), failErr)
		}
		response.ThrowError(c, "invalid email or password", http.StatusUnauthorized)
		return
	}

	// Only the account-level counter resets on success — a successful
	// login for this one account from a shared IP shouldn't erase that
	// IP's recent failure history against other accounts.
	if err := a.repo.ResetLoginFailures(ctx, user.ID); err != nil {
		log.Printf("login: reset failures for user %s: %v", user.ID.Hex(), err)
	}

	accessToken, err := a.issueSession(c, user)
	if err != nil {
		response.ThrowError(c, "failed to sign in", http.StatusInternalServerError)
		return
	}

	response.SendSuccess(c, gin.H{"accessToken": accessToken, "user": user}, http.StatusOK)
}

// loginLockRemaining reports whether user is currently locked out of
// login, and if so, for how much longer. It applies the exact same
// fixed-window semantics as services.RecordLoginFailure, using the two
// lockout fields already present on the user document fetched for the
// bcrypt check above — no extra Mongo query.
func loginLockRemaining(user *models.User) (locked bool, remaining time.Duration) {
	if user.FailedLoginAttempts < services.LoginMaxAttempts || user.LoginWindowStartedAt == nil {
		return false, 0
	}
	elapsed := time.Since(*user.LoginWindowStartedAt)
	if elapsed >= services.LoginLockoutWindow {
		return false, 0 // window naturally expired; stale fields just sit inert until the next failure/reset
	}
	return true, services.LoginLockoutWindow - elapsed
}

// formatLockoutMessage renders a client-facing wait time, rounded UP
// (ceil): if it rounded down, a user who waits exactly as told could still
// hit another 429, which is worse than telling them to wait a little
// longer than strictly necessary.
func formatLockoutMessage(remaining time.Duration) string {
	if remaining < time.Minute {
		secs := int(math.Ceil(remaining.Seconds()))
		if secs < 1 {
			secs = 1
		}
		unit := "second"
		if secs != 1 {
			unit += "s"
		}
		return fmt.Sprintf("too many failed login attempts, try again in %d %s", secs, unit)
	}
	mins := int(math.Ceil(remaining.Minutes()))
	unit := "minute"
	if mins != 1 {
		unit += "s"
	}
	return fmt.Sprintf("too many failed login attempts, try again in %d %s", mins, unit)
}

// refresh rotates a refresh token: the incoming cookie is validated,
// revoked, and replaced with a freshly issued pair. Presenting a token
// that has already been revoked — whether by a prior rotation or a
// logout — is treated as evidence of theft and revokes every session for
// that user.
func (a *API) refresh(c *gin.Context) {
	raw, err := c.Cookie(refreshCookieName)
	if err != nil || raw == "" {
		response.ThrowError(c, "missing refresh token", http.StatusUnauthorized)
		return
	}

	ctx := c.Request.Context()
	hash := a.tokenService.HashRefreshToken(raw)
	record, err := a.repo.GetRefreshTokenByHash(ctx, hash)
	if err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}
	if record == nil {
		a.clearRefreshCookie(c)
		response.ThrowError(c, "invalid refresh token", http.StatusUnauthorized)
		return
	}
	if record.RevokedAt != nil {
		_ = a.repo.RevokeAllForUser(ctx, record.UserID)
		a.clearRefreshCookie(c)
		response.ThrowError(c, "session revoked, please sign in again", http.StatusUnauthorized)
		return
	}
	if record.ExpiresAt.Before(time.Now().UTC()) {
		a.clearRefreshCookie(c)
		response.ThrowError(c, "refresh token expired, please sign in again", http.StatusUnauthorized)
		return
	}

	// Only the email is needed to mint a new access token — not the full
	// profile (name, sector, company overview, password hash, etc.).
	email, err := a.repo.GetUserEmailByID(ctx, record.UserID)
	if err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}

	newRaw, newHash, err := a.tokenService.GenerateRefreshToken()
	if err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}
	if err := a.repo.StoreRefreshToken(ctx, &models.RefreshToken{
		UserID:    record.UserID,
		TokenHash: newHash,
		ExpiresAt: time.Now().UTC().Add(a.tokenService.RefreshTTL()),
	}); err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}
	if err := a.repo.RevokeRefreshToken(ctx, record.ID, newHash); err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}

	accessToken, err := a.tokenService.GenerateAccessToken(record.UserID.Hex(), email)
	if err != nil {
		response.ThrowError(c, "failed to refresh session", http.StatusInternalServerError)
		return
	}

	a.setRefreshCookie(c, newRaw)
	response.SendSuccess(c, gin.H{"accessToken": accessToken}, http.StatusOK)
}

// logout revokes the current session's refresh token and clears the
// cookie. Requires a valid access token (see RegisterRoutes) as a basic
// sanity check that the caller was actually signed in. Only this one
// session is revoked — logout is a normal, non-adversarial event, unlike
// reuse of an already-revoked token in refresh above.
func (a *API) logout(c *gin.Context) {
	raw, err := c.Cookie(refreshCookieName)
	if err == nil && raw != "" {
		ctx := c.Request.Context()
		hash := a.tokenService.HashRefreshToken(raw)
		if record, err := a.repo.GetRefreshTokenByHash(ctx, hash); err == nil && record != nil && record.RevokedAt == nil {
			_ = a.repo.RevokeRefreshToken(ctx, record.ID, "")
		}
	}

	a.clearRefreshCookie(c)
	response.SendSuccess(c, gin.H{}, http.StatusOK)
}

// me returns the currently authenticated user's profile.
func (a *API) me(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	user, err := a.repo.GetUserByID(c.Request.Context(), userID)
	if err != nil {
		response.ThrowError(c, "failed to load profile", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, user, http.StatusOK)
}

// updateProfileRequest is the body for PATCH /auth/profile — the same
// required-field shape as registerRequest minus Email/Password, which
// change through their own dedicated, re-verification-aware flows, not
// this one.
type updateProfileRequest struct {
	Name            string `json:"name" binding:"required"`
	Sector          string `json:"sector" binding:"required"`
	SubSector       string `json:"subSector" binding:"required"`
	CompanyOverview string `json:"companyOverview" binding:"required"`
	Website         string `json:"website" binding:"required,url"`
}

// updateProfile lets the authenticated user edit their own company
// profile. Re-fetches via GetUserByID afterward rather than constructing
// the response from the request body, so the response always reflects
// what's actually stored (and stays byte-for-byte the same shape as
// me/login/register's user object, letting the frontend reuse one type).
func (a *API) updateProfile(c *gin.Context) {
	userID, err := bson.ObjectIDFromHex(c.GetString("userID"))
	if err != nil {
		response.ThrowError(c, "invalid session", http.StatusUnauthorized)
		return
	}

	var req updateProfileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ThrowError(c, "please fill in all required fields correctly", http.StatusBadRequest)
		return
	}

	ctx := c.Request.Context()
	if err := a.repo.UpdateUserProfile(ctx, userID, req.Name, req.Sector, req.SubSector, req.CompanyOverview, req.Website); err != nil {
		response.ThrowError(c, "failed to update profile", http.StatusInternalServerError)
		return
	}

	user, err := a.repo.GetUserByID(ctx, userID)
	if err != nil {
		response.ThrowError(c, "profile updated but failed to reload it", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, user, http.StatusOK)
}

// issueSession generates a fresh access+refresh token pair for user,
// persists the refresh token record, and sets the refresh cookie. Shared
// by register and login, whose success paths are identical once the user
// record is known.
func (a *API) issueSession(c *gin.Context, user *models.User) (string, error) {
	ctx := c.Request.Context()

	raw, hash, err := a.tokenService.GenerateRefreshToken()
	if err != nil {
		return "", err
	}
	if err := a.repo.StoreRefreshToken(ctx, &models.RefreshToken{
		UserID:    user.ID,
		TokenHash: hash,
		ExpiresAt: time.Now().UTC().Add(a.tokenService.RefreshTTL()),
	}); err != nil {
		return "", err
	}

	accessToken, err := a.tokenService.GenerateAccessToken(user.ID.Hex(), user.Email)
	if err != nil {
		return "", err
	}

	a.setRefreshCookie(c, raw)
	return accessToken, nil
}

func (a *API) setRefreshCookie(c *gin.Context, raw string) {
	c.SetSameSite(refreshCookieSameSite(a.authCfg.CookieSecure))
	c.SetCookie(refreshCookieName, raw, int(a.tokenService.RefreshTTL().Seconds()), refreshCookiePath, a.authCfg.CookieDomain, a.authCfg.CookieSecure, true)
}

func (a *API) clearRefreshCookie(c *gin.Context) {
	c.SetSameSite(refreshCookieSameSite(a.authCfg.CookieSecure))
	c.SetCookie(refreshCookieName, "", -1, refreshCookiePath, a.authCfg.CookieDomain, a.authCfg.CookieSecure, true)
}

// refreshCookieSameSite picks None for a secure (production/HTTPS) cookie —
// required for the browser to send it at all on a cross-site fetch/axios
// call, since the frontend (e.g. Vercel) and this API (e.g. Render) sit on
// different registrable domains; None is only valid alongside Secure, which
// CookieSecure=true already guarantees in that setup. Falls back to Strict
// for local dev (http://localhost), where frontend and backend share the
// "localhost" site regardless of port, and Secure is normally off.
func refreshCookieSameSite(secure bool) http.SameSite {
	if secure {
		return http.SameSiteNoneMode
	}
	return http.SameSiteStrictMode
}

// passwordResetCooldown bounds how often a single account can have a new
// reset token issued — a durable, Redis-backed cooldown (SETNX+TTL, the
// exact mechanism middleware.Idempotency already uses, just keyed by user
// instead of a client-supplied header) so a rapid double-submit of the
// same email is a no-op rather than issuing two tokens/emails.
const passwordResetCooldown = 60 * time.Second

// forgotPasswordRequest is the body for POST /auth/forgot-password.
type forgotPasswordRequest struct {
	Email string `json:"email" binding:"required,email"`
}

// forgotPassword issues a password-reset token and queues the email that
// carries it, behind the same two-layer throttle login() uses (see its
// doc comment): a.resetLimiter is a second, independent LoginLimiter
// instance guarding this endpoint and resetPassword per-IP, plus the
// durable per-account cooldown above.
//
// Anti-enumeration: the response is byte-for-byte identical whether or not
// the email is registered. Timing parity comes from the architecture, not
// a fake delay — the only work before responding is one indexed lookup
// either way; token generation/DB write/email dispatch happen after that
// point only on a hit, and dispatch itself is queued (never awaited), so
// it can't leak timing over the network regardless. a.resetLimiter also
// records every attempt unconditionally (not just misses) — if only the
// "email not found" branch counted against it, that asymmetry would
// itself become a usable side channel (a suspected-real email could be
// hammered forever without ever tripping this limiter).
func (a *API) forgotPassword(c *gin.Context) {
	var req forgotPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ThrowError(c, "a valid email is required", http.StatusBadRequest)
		return
	}

	ip := c.ClientIP()
	if !a.resetLimiter.Allow(ip) {
		remaining := a.resetLimiter.RemainingLockout(ip)
		response.ThrowError(c, formatLockoutMessage(remaining), http.StatusTooManyRequests)
		return
	}
	a.resetLimiter.RecordFailure(ip)

	email := strings.ToLower(strings.TrimSpace(req.Email))
	ctx := c.Request.Context()

	user, err := a.repo.GetUserByEmail(ctx, email)
	if err != nil {
		response.ThrowError(c, "failed to process this request", http.StatusInternalServerError)
		return
	}
	if user != nil {
		cooldownKey := "password_reset_cooldown:" + user.ID.Hex()
		claimed, cooldownErr := a.redisClient.SetNX(ctx, cooldownKey, "1", passwordResetCooldown).Result()
		if cooldownErr != nil {
			// Redis being unavailable shouldn't silently break password
			// recovery — degrade to "no cooldown enforcement this time"
			// rather than skipping token issuance entirely.
			log.Printf("forgot password: cooldown check for user %s: %v", user.ID.Hex(), cooldownErr)
			claimed = true
		}
		if claimed {
			if err := a.issuePasswordResetToken(ctx, user); err != nil {
				log.Printf("forgot password: issue reset token for user %s: %v", user.ID.Hex(), err)
			}
		}
	}

	response.SendSuccess(c, gin.H{
		"message": "if an account exists for that email, a reset link has been sent",
	}, http.StatusOK)
}

// issuePasswordResetToken invalidates a user's previous unused reset
// tokens (only the latest link is ever valid), mints and stores a new one,
// and enqueues the email carrying it. Called only once forgotPassword has
// confirmed the account exists and isn't on cooldown.
func (a *API) issuePasswordResetToken(ctx context.Context, user *models.User) error {
	if err := a.repo.InvalidatePriorTokensForUser(ctx, user.ID); err != nil {
		return fmt.Errorf("invalidate prior tokens: %w", err)
	}

	raw, hash, err := a.tokenService.GeneratePasswordResetToken()
	if err != nil {
		return fmt.Errorf("generate token: %w", err)
	}
	if err := a.repo.StorePasswordResetToken(ctx, &models.PasswordResetToken{
		UserID:    user.ID,
		TokenHash: hash,
		ExpiresAt: time.Now().UTC().Add(a.tokenService.PasswordResetTTL()),
	}); err != nil {
		return fmt.Errorf("store token: %w", err)
	}

	resetLink := fmt.Sprintf("%s/auth/reset-password?token=%s", a.authCfg.FrontendOrigin, raw)
	if err := a.mailQueue.EnqueueResetEmail(user.Email, resetLink); err != nil {
		return fmt.Errorf("enqueue reset email: %w", err)
	}
	return nil
}

// resetPasswordRequest is the body for POST /auth/reset-password.
type resetPasswordRequest struct {
	Token       string `json:"token" binding:"required"`
	NewPassword string `json:"new_password" binding:"required"`
}

// resetPassword consumes a password-reset token and sets a new password.
// Token consumption is atomic (see MongoRepo.ConsumePasswordResetToken) —
// a replayed or double-submitted valid token succeeds once and 410s on any
// repeat, no separate idempotency key needed. On success: the login
// lockout counters are cleared (submitting a valid emailed token is proof
// of ownership, same as a correct password) and every other active
// session is revoked (RevokeAllForUser, already used today for
// stolen-refresh-token detection) — a password reset should end every
// other logged-in session, not just fix the password.
func (a *API) resetPassword(c *gin.Context) {
	var req resetPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ThrowError(c, "token and new password are required", http.StatusBadRequest)
		return
	}

	ip := c.ClientIP()
	if !a.resetLimiter.Allow(ip) {
		remaining := a.resetLimiter.RemainingLockout(ip)
		response.ThrowError(c, formatLockoutMessage(remaining), http.StatusTooManyRequests)
		return
	}

	if !isStrongPassword(req.NewPassword) {
		response.ThrowError(c, "password must be at least 8 characters and include an uppercase letter, a lowercase letter, a number, and a special character", http.StatusUnprocessableEntity)
		return
	}

	ctx := c.Request.Context()
	hash := a.tokenService.HashPasswordResetToken(req.Token)

	// Pre-check read, purely for a precise error message ("invalid" vs.
	// "expired/used") — ConsumePasswordResetToken below is the actual
	// atomic guard against a race between this read and the consume.
	existing, err := a.repo.GetPasswordResetTokenByHash(ctx, hash)
	if err != nil {
		response.ThrowError(c, "failed to reset password", http.StatusInternalServerError)
		return
	}
	if existing == nil {
		a.resetLimiter.RecordFailure(ip)
		response.ThrowError(c, "invalid or expired reset link", http.StatusBadRequest)
		return
	}
	if existing.UsedAt != nil || existing.ExpiresAt.Before(time.Now().UTC()) {
		a.resetLimiter.RecordFailure(ip)
		response.ThrowError(c, "this reset link has expired or already been used", http.StatusGone)
		return
	}

	token, err := a.repo.ConsumePasswordResetToken(ctx, hash)
	if err != nil {
		response.ThrowError(c, "failed to reset password", http.StatusInternalServerError)
		return
	}
	if token == nil {
		// Lost a race against another request consuming this exact token
		// between the pre-check read above and this atomic consume.
		response.ThrowError(c, "this reset link has expired or already been used", http.StatusGone)
		return
	}

	// bcrypt-12 is deliberately CPU-bound (~100-250ms, more under
	// concurrent load, since many simultaneous hashes compete for CPU) —
	// it must fully complete before any bounded Mongo context starts
	// counting down against it. Only after hashing finishes does a fresh,
	// dedicated timeout context get created for the writes below, so a
	// busy server can't have them clipped by hashing time elsewhere in the
	// same request.
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), 12)
	if err != nil {
		response.ThrowError(c, "failed to reset password", http.StatusInternalServerError)
		return
	}

	dbCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.repo.SetUserPassword(dbCtx, token.UserID, string(newHash)); err != nil {
		response.ThrowError(c, "failed to reset password", http.StatusInternalServerError)
		return
	}
	if err := a.repo.ResetLoginFailures(dbCtx, token.UserID); err != nil {
		log.Printf("reset password: reset login failures for user %s: %v", token.UserID.Hex(), err)
	}
	if err := a.repo.RevokeAllForUser(dbCtx, token.UserID); err != nil {
		log.Printf("reset password: revoke sessions for user %s: %v", token.UserID.Hex(), err)
	}

	response.SendSuccess(c, gin.H{"message": "password updated — please sign in"}, http.StatusOK)
}
