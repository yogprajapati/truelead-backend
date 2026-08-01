package handlers

import (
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

	"github.com/yogprajapati/sales-agentic/models"
	"github.com/yogprajapati/sales-agentic/response"
	"github.com/yogprajapati/sales-agentic/services"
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
