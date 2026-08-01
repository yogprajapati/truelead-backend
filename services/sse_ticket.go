package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// sseTicketTTL bounds how long a ticket is valid if never consumed —
// generous enough to cover the round trip from minting it to the browser
// opening the EventSource connection, without lingering in Redis if a
// client never follows through.
const sseTicketTTL = 30 * time.Second

// EventSource cannot set an Authorization header, so the SSE stream
// (GET /api/v1/events) is authenticated via a one-time ticket instead of
// the normal bearer token — a short-lived, single-use, random value that
// reveals nothing about the user's real access token even if it ends up
// in a server access log or browser history, unlike putting the actual
// JWT in the URL would.

// GenerateSSETicket mints a fresh one-time ticket for userID (already
// authenticated via the normal Bearer flow — see handlers/events.go's
// eventsTicket) and stores it in Redis, valid until ConsumeSSETicket
// redeems or sseTicketTTL elapses, whichever comes first.
func GenerateSSETicket(ctx context.Context, rdb *redis.Client, userID string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate sse ticket: %w", err)
	}
	ticket := hex.EncodeToString(raw)

	if err := rdb.Set(ctx, sseTicketKey(ticket), userID, sseTicketTTL).Err(); err != nil {
		return "", fmt.Errorf("store sse ticket: %w", err)
	}
	return ticket, nil
}

// ConsumeSSETicket atomically fetches and deletes a ticket (Redis GETDEL),
// so it can only ever be redeemed once — a ticket seen in a URL (logs,
// browser history, a proxy) is worthless to replay after the legitimate
// client's first connection attempt. Returns ("", false, nil) if the
// ticket doesn't exist or already expired/was consumed.
func ConsumeSSETicket(ctx context.Context, rdb *redis.Client, ticket string) (userID string, ok bool, err error) {
	userID, err = rdb.GetDel(ctx, sseTicketKey(ticket)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("consume sse ticket: %w", err)
	}
	return userID, true, nil
}

func sseTicketKey(ticket string) string {
	return "sse_ticket:" + ticket
}
