package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/middleware"
	"github.com/UnfriendlyMonkey/hsn/internal/broker"
	"github.com/coder/websocket"
)

type FeedWebSocket struct{ hub *broker.NotificationHub }

func NewFeedWebSocket(hub *broker.NotificationHub) *FeedWebSocket { return &FeedWebSocket{hub: hub} }

func (h *FeedWebSocket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, ok := middleware.UserIDFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	sub, err := h.hub.Subscribe(r.Context(), user)
	if err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	defer sub.Close()
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Done():
			return
		case msg := <-sub.Messages():
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				return
			}
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}
