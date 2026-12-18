package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
)

type Event struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

// Notifier posts events to a Home Assistant webhook; without one it only logs.
type Notifier struct {
	url  string
	hc   *http.Client
	sent map[string]bool
}

func newNotifier(url string) *Notifier {
	return &Notifier{url: url, hc: newHTTPClient(), sent: map[string]bool{}}
}

// Send delivers an event once per ID. A failed delivery is tried again the next
// time the same event comes up.
func (n *Notifier) Send(ctx context.Context, e Event) {
	if n.sent[e.ID] {
		return
	}
	slog.Warn(e.Title, "kind", e.Kind, "message", e.Message)
	if n.post(ctx, e) {
		n.sent[e.ID] = true
	}
}

// Resolve lets an event with this ID be sent again.
func (n *Notifier) Resolve(id string) { delete(n.sent, id) }

// Heartbeat tells Home Assistant that a poll succeeded.
func (n *Notifier) Heartbeat(ctx context.Context) { n.post(ctx, Event{Kind: "heartbeat"}) }

func (n *Notifier) post(ctx context.Context, e Event) bool {
	if n.url == "" {
		return true
	}
	b, err := json.Marshal(e)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(b))
	if err != nil {
		slog.Error("HA_WEBHOOK_URL is not a valid address")
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if err := doJSON(n.hc, "home assistant", req, nil); err != nil {
		slog.Error("notification not delivered", "kind", e.Kind, "error", err)
		return false
	}
	return true
}
