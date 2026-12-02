package broker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/dto"
	"github.com/google/uuid"
)

func TestNotificationHubReconnect(t *testing.T) {
	url := os.Getenv("TEST_WS_AMQP_URL")
	if url == "" {
		t.Skip("TEST_WS_AMQP_URL is not set")
	}
	hub := NewNotificationHub(url)
	defer hub.Close()
	user := uuid.New()
	sub, err := hub.Subscribe(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	hub.mu.Lock()
	err = hub.socket.Close()
	hub.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber was not disconnected")
	}
	reconnected, err := hub.Subscribe(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	post := dto.PostPosted{PostID: uuid.NewString(), PostText: "after reconnect", AuthorUserID: uuid.NewString()}
	if err := NewPublisher(url).NotifyPost(context.Background(), user, post); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reconnected.Messages():
	case <-time.After(5 * time.Second):
		t.Fatal("no notification after reconnect")
	}
}
