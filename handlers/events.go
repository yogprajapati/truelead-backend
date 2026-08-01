package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yogprajapati/truelead-backend/response"
	"github.com/yogprajapati/truelead-backend/services"
)

// sseHeartbeatInterval bounds how long the stream can stay silent before
// sending a comment line to keep it alive. Without this, a long gap
// between real events could let an idle-timeout on the client, or any
// reverse proxy sitting in front of this server, silently drop the
// connection well before either side notices via a real error.
const sseHeartbeatInterval = 25 * time.Second

// eventsTicket mints a one-time SSE ticket for the authenticated caller.
// Called with a normal Bearer token (it's under protectedAuth), unlike
// the SSE stream itself, which can't carry one.
func (a *API) eventsTicket(c *gin.Context) {
	userID := c.GetString("userID")
	ticket, err := services.GenerateSSETicket(c.Request.Context(), a.redisClient, userID)
	if err != nil {
		response.ThrowError(c, "failed to start live updates", http.StatusInternalServerError)
		return
	}
	response.SendSuccess(c, gin.H{"ticket": ticket}, http.StatusOK)
}

// streamEvents opens a Server-Sent Events connection pushing this user's
// batch/lead completion events as they happen (see workflow.EventBroker),
// replacing polling entirely. Authenticated via a one-time ticket in the
// query string (see eventsTicket/services.ConsumeSSETicket) rather than a
// bearer header, since the browser's EventSource API can't set custom
// request headers.
func (a *API) streamEvents(c *gin.Context) {
	ticket := c.Query("ticket")
	if ticket == "" {
		response.ThrowError(c, "missing ticket query parameter", http.StatusUnauthorized)
		return
	}

	userID, ok, err := services.ConsumeSSETicket(c.Request.Context(), a.redisClient, ticket)
	if err != nil {
		response.ThrowError(c, "failed to validate ticket", http.StatusInternalServerError)
		return
	}
	if !ok {
		response.ThrowError(c, "invalid or expired ticket", http.StatusUnauthorized)
		return
	}

	events, unsubscribe := a.eventBroker.Subscribe(userID)
	defer unsubscribe()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	// Disables response buffering on nginx-style reverse proxies, should
	// this ever run behind one — without it, events could sit unflushed
	// for seconds, defeating the point of a push channel.
	c.Header("X-Accel-Buffering", "no")

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	c.Stream(func(w io.Writer) bool {
		select {
		case event, open := <-events:
			if !open {
				return false
			}
			data, err := json.Marshal(event)
			if err != nil {
				return true
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			return true
		case <-heartbeat.C:
			// A leading colon marks an SSE comment line — ignored by
			// EventSource's onmessage, but keeps the connection visibly
			// alive end-to-end.
			fmt.Fprint(w, ": heartbeat\n\n")
			return true
		case <-c.Request.Context().Done():
			return false
		}
	})
}
