package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/yogprajapati/truelead-backend/response"
	"github.com/yogprajapati/truelead-backend/services"
)

// RequireAuth validates the "Authorization: Bearer <token>" header against
// ts and, on success, stores the authenticated user ID in the Gin context
// under "userID" for downstream handlers to read.
func RequireAuth(ts *services.TokenService) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(header, prefix) {
			response.ThrowError(c, "missing access token", http.StatusUnauthorized)
			return
		}

		claims, err := ts.ParseAccessToken(strings.TrimPrefix(header, prefix))
		if err != nil {
			response.ThrowError(c, "invalid or expired access token", http.StatusUnauthorized)
			return
		}

		c.Set("userID", claims.Subject)
		c.Next()
	}
}
