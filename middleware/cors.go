// Package middleware holds cross-cutting Gin handler chains (CORS, auth,
// rate limiting) shared across route groups.
package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// CORS allows cross-origin requests from a single, exact frontend origin,
// with credentials (cookies) enabled. The origin must be echoed exactly —
// browsers reject "Access-Control-Allow-Origin: *" combined with
// "Access-Control-Allow-Credentials: true", which the refresh-token cookie
// requires.
func CORS(allowedOrigin string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", allowedOrigin)
		c.Header("Access-Control-Allow-Credentials", "true")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		// X-Idempotency-Key is Phase 1's upload idempotency guard (see
		// middleware.Idempotency) — a custom header, so the browser's
		// preflight blocks it unless explicitly allowlisted here, same as
		// Authorization.
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Idempotency-Key")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
