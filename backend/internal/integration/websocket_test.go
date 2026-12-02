package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/dto"
	"github.com/UnfriendlyMonkey/hsn/internal/api/http/handler"
	"github.com/UnfriendlyMonkey/hsn/internal/api/http/resource"
	"github.com/UnfriendlyMonkey/hsn/internal/broker"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type websocketTokens map[uuid.UUID]uuid.UUID

func (tokens websocketTokens) LookupUserID(_ context.Context, token uuid.UUID) (uuid.UUID, error) {
	user, ok := tokens[token]
	if !ok {
		return uuid.Nil, sql.ErrNoRows
	}
	return user, nil
}

// TEST_WS_AMQP_URL must point to an isolated broker.
func TestWebSocketDelivery(t *testing.T) {
	url := os.Getenv("TEST_WS_AMQP_URL")
	if url == "" {
		t.Skip("TEST_WS_AMQP_URL is not set")
	}
	alice, bob, aliceToken, bobToken := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tokens := websocketTokens{aliceToken: alice, bobToken: bob}
	newServer := func() (*httptest.Server, *broker.NotificationHub) {
		hub := broker.NewNotificationHub(url)
		router := resource.NewRouter(nil, nil, nil, nil, tokens, handler.NewFeedWebSocket(hub))
		srv := httptest.NewServer(router)
		t.Cleanup(func() { hub.Close(); srv.Close() })
		return srv, hub
	}
	first, _ := newServer()
	second, _ := newServer()
	endpoint := func(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") + "/post/feed/posted" }
	_, resp, err := websocket.Dial(context.Background(), endpoint(first), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: response=%v err=%v", resp, err)
	}
	dial := func(s *httptest.Server, token uuid.UUID) *websocket.Conn {
		t.Helper()
		header := http.Header{"Authorization": []string{"Bearer " + token.String()}}
		conn, _, err := websocket.Dial(context.Background(), endpoint(s), &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	aliceSockets := []*websocket.Conn{dial(first, aliceToken), dial(first, aliceToken), dial(second, aliceToken)}
	bobSocket := dial(first, bobToken)
	post := dto.PostPosted{PostID: uuid.NewString(), PostText: "hello", AuthorUserID: bob.String()}
	publisher := broker.NewPublisher(url)
	if err := publisher.NotifyPost(context.Background(), alice, post); err != nil {
		t.Fatal(err)
	}
	for _, conn := range aliceSockets {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, body, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		var received dto.PostPosted
		if err := json.Unmarshal(body, &received); err != nil || received != post {
			t.Fatalf("received %s: %v", body, err)
		}
	}
	type readResult struct {
		body []byte
		err  error
	}
	bobRead := make(chan readResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, body, err := bobSocket.Read(ctx)
		bobRead <- readResult{body, err}
	}()
	select {
	case got := <-bobRead:
		t.Fatalf("bob received alice's event: %s %v", got.body, got.err)
	case <-time.After(150 * time.Millisecond):
	}
	otherPost := dto.PostPosted{PostID: uuid.NewString(), PostText: "bob only", AuthorUserID: alice.String()}
	if err := publisher.NotifyPost(context.Background(), bob, otherPost); err != nil {
		t.Fatal(err)
	}
	got := <-bobRead
	var received dto.PostPosted
	if got.err != nil || json.Unmarshal(got.body, &received) != nil || received != otherPost {
		t.Fatalf("bob received %s: %v", got.body, got.err)
	}
}
