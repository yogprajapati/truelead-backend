package services

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/yogprajapati/truelead-backend/config"
)

// ErrInvalidAccessToken is returned by ParseAccessToken when the token is
// malformed, unsigned by us, or expired.
var ErrInvalidAccessToken = errors.New("invalid or expired access token")

// AccessClaims are the JWT claims carried in an access token. The user ID
// is carried in the standard "sub" claim (RegisteredClaims.Subject) rather
// than a second custom field, to avoid two struct fields both mapping to
// the same JSON key "sub".
type AccessClaims struct {
	Email string `json:"email"`
	jwt.RegisteredClaims
}

// TokenService issues and validates access tokens (short-lived, signed
// JWTs), refresh tokens, and password-reset tokens (the latter two are
// opaque random values, authenticated purely by their hashed record in
// MongoDB — see services/mongo_repo_auth.go and
// services/mongo_repo_password_reset.go).
type TokenService struct {
	accessSecret        []byte
	refreshPepper       []byte
	passwordResetPepper []byte
	accessTTL           time.Duration
	refreshTTL          time.Duration
	passwordResetTTL    time.Duration
}

// NewTokenService builds a TokenService from the loaded Auth config.
func NewTokenService(cfg config.Auth) *TokenService {
	return &TokenService{
		accessSecret:        []byte(cfg.JWTAccessSecret),
		refreshPepper:       []byte(cfg.JWTRefreshSecret),
		passwordResetPepper: []byte(cfg.PasswordResetSecret),
		accessTTL:           cfg.AccessTTL,
		refreshTTL:          cfg.RefreshTTL,
		passwordResetTTL:    cfg.PasswordResetTokenTTL,
	}
}

// PasswordResetTTL exposes the configured password-reset token lifetime.
func (ts *TokenService) PasswordResetTTL() time.Duration {
	return ts.passwordResetTTL
}

// RefreshTTL exposes the configured refresh-token lifetime, e.g. for
// setting the refresh cookie's MaxAge.
func (ts *TokenService) RefreshTTL() time.Duration {
	return ts.refreshTTL
}

// GenerateAccessToken issues a signed, short-lived JWT for a user.
func (ts *TokenService) GenerateAccessToken(userID, email string) (string, error) {
	now := time.Now().UTC()
	claims := AccessClaims{
		Email: email,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ts.accessTTL)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(ts.accessSecret)
	if err != nil {
		return "", fmt.Errorf("sign access token: %w", err)
	}
	return signed, nil
}

// ParseAccessToken validates a bearer token string and returns its claims.
func (ts *TokenService) ParseAccessToken(tokenString string) (*AccessClaims, error) {
	claims := &AccessClaims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return ts.accessSecret, nil
	})
	if err != nil || !token.Valid {
		return nil, ErrInvalidAccessToken
	}
	return claims, nil
}

// GenerateRefreshToken creates a new opaque refresh token: raw is the
// random value to send back to the client (in the HttpOnly cookie only —
// never stored anywhere), hash is what gets persisted so the raw value can
// later be looked up without ever storing it directly.
func (ts *TokenService) GenerateRefreshToken() (raw string, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate refresh token: %w", err)
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	return raw, ts.HashRefreshToken(raw), nil
}

// HashRefreshToken computes the HMAC-SHA256 hash (hex-encoded) of a raw
// refresh token value, used both when minting a new token and when
// looking up an incoming cookie value.
func (ts *TokenService) HashRefreshToken(raw string) string {
	mac := hmac.New(sha256.New, ts.refreshPepper)
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

// GeneratePasswordResetToken creates a new opaque password-reset token:
// raw is the random value embedded in the emailed reset link (never
// stored anywhere), hash is what gets persisted. Same shape as
// GenerateRefreshToken, but hashed with its own pepper (passwordResetPepper,
// not refreshPepper) so the two token families can't be confused or
// cross-validated against each other's hashes.
func (ts *TokenService) GeneratePasswordResetToken() (raw string, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate password reset token: %w", err)
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	return raw, ts.HashPasswordResetToken(raw), nil
}

// HashPasswordResetToken computes the HMAC-SHA256 hash (hex-encoded) of a
// raw password-reset token value.
func (ts *TokenService) HashPasswordResetToken(raw string) string {
	mac := hmac.New(sha256.New, ts.passwordResetPepper)
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}
