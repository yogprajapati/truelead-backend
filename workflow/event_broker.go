package workflow

import "sync"

// Event is a small, structured status-change notification pushed to a
// user's browser over SSE (see handlers/events.go) — never a full
// lead/batch document, just enough for the client to know what changed
// and refetch that one row if it needs more detail.
type Event struct {
	Type    string `json:"type"` // EventTypeLeadComplete or EventTypeBatchComplete
	BatchID string `json:"batch_id"`
	LeadID  string `json:"lead_id,omitempty"`
	Status  string `json:"status"`
}

// Event types published by the enrichment task handler (see
// workflow/task_queue.go's processEnrichLead).
const (
	EventTypeLeadComplete  = "LEAD_COMPLETE"
	EventTypeBatchComplete = "BATCH_COMPLETE"
)

// EventBroker fans out Events to every browser tab a user currently has
// connected via SSE, keyed by user ID (hex string). It replaces polling:
// the enrichment queue publishes here as work finishes, and the SSE
// handler's per-connection subscriber channel is what streams events out
// to the client — no shared state between unrelated users' connections.
type EventBroker struct {
	mu   sync.RWMutex
	subs map[string][]chan Event
}

// NewEventBroker builds an empty broker.
func NewEventBroker() *EventBroker {
	return &EventBroker{subs: make(map[string][]chan Event)}
}

// Subscribe registers a new subscriber channel for userID and returns it
// along with an unsubscribe function the caller must call exactly once
// (typically via defer) when the connection ends, so the channel is
// removed and closed rather than leaking.
func (b *EventBroker) Subscribe(userID string) (<-chan Event, func()) {
	ch := make(chan Event, 16)

	b.mu.Lock()
	b.subs[userID] = append(b.subs[userID], ch)
	b.mu.Unlock()

	unsubscribe := func() {
		b.mu.Lock()
		defer b.mu.Unlock()

		chans := b.subs[userID]
		for i, c := range chans {
			if c == ch {
				b.subs[userID] = append(chans[:i], chans[i+1:]...)
				break
			}
		}
		if len(b.subs[userID]) == 0 {
			delete(b.subs, userID)
		}
		close(ch)
	}
	return ch, unsubscribe
}

// Publish delivers event to every subscriber currently connected for
// userID (typically zero or one per browser tab, more if a user has
// several tabs open). A subscriber whose buffer is full is skipped rather
// than blocking Publish — a slow/stuck client must never stall enrichment
// task processing, which is what calls this.
func (b *EventBroker) Publish(userID string, event Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, ch := range b.subs[userID] {
		select {
		case ch <- event:
		default:
		}
	}
}
