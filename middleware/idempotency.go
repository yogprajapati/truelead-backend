package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/yogprajapati/truelead-backend/response"
)

// idempotencyKeyTTL bounds how long a key is remembered. 24h comfortably
// covers "did the client already retry this exact upload", without
// growing Redis unbounded — the key is dropped automatically after this.
const idempotencyKeyTTL = 24 * time.Hour

const idempotencyHeader = "X-Idempotency-Key"

// Idempotency guards a route against duplicate submissions (e.g. a client
// retrying a slow upload it assumes failed). Every request must carry an
// X-Idempotency-Key header; the first request to present a given key wins
// and proceeds, using Redis SETNX as the atomic "claim this key" op — no
// read-then-write race between two concurrent requests with the same key.
// Any later request with the same key is rejected with 409 before it ever
// reaches Mongo/the task queue.
func Idempotency(rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader(idempotencyHeader)
		if key == "" {
			response.ThrowError(c, "missing "+idempotencyHeader+" header", http.StatusBadRequest)
			return
		}

		redisKey := "idempotency:" + key
		ok, err := rdb.SetNX(c.Request.Context(), redisKey, "1", idempotencyKeyTTL).Result()
		if err != nil {
			response.ThrowError(c, "failed to verify request uniqueness", http.StatusInternalServerError)
			return
		}
		if !ok {
			response.ThrowError(c, "a request with this idempotency key was already processed", http.StatusConflict)
			return
		}

		c.Next()
	}
}
