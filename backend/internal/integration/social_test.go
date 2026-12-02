package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/api/http/dto"
	"github.com/UnfriendlyMonkey/hsn/internal/api/http/handler"
	"github.com/UnfriendlyMonkey/hsn/internal/api/http/resource"
	"github.com/UnfriendlyMonkey/hsn/internal/broker"
	"github.com/UnfriendlyMonkey/hsn/internal/cache"
	"github.com/UnfriendlyMonkey/hsn/internal/outbox"
	"github.com/UnfriendlyMonkey/hsn/internal/service"
	"github.com/UnfriendlyMonkey/hsn/internal/storage/postgres"
	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// The test creates and drops an isolated schema; existing application data is untouched.
func TestSocialEndpointsPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "test_social_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Error(err)
		}
	}()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema+",public")
	u.RawQuery = q.Encode()
	db, err := postgres.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, file := range []string{"init/init.sql", "0004_friends_posts_feed.sql", "0006_post_created_outbox.sql"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "database", "migrations", file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE dialog_messages (
		dialog_id UUID NOT NULL,
		id UUID NOT NULL,
		sender_id UUID NOT NULL,
		recipient_id UUID NOT NULL,
		text TEXT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (dialog_id, id)
	)`); err != nil {
		t.Fatal(err)
	}
	alice, bob := uuid.New(), uuid.New()
	aliceToken, bobToken := uuid.New(), uuid.New()
	_, err = db.ExecContext(ctx, `INSERT INTO users (id, first_name, second_name, password_hash) VALUES ($1,'A','A','x'),($2,'B','B','x')`, alice, bob)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO auth_tokens (token, user_id, expires_at) VALUES ($1,$2,now()+interval '1 hour'),($3,$4,now()+interval '1 hour')`, aliceToken, alice, bobToken, bob)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := postgres.NewCluster(ctx, u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.Close()
	users := postgres.NewUserRepo(cluster)
	tokens := postgres.NewTokenRepo(cluster)
	social := service.NewSocialService(postgres.NewSocialRepo(cluster)).WithDialogs(service.NewDialogService(postgres.NewDialogRepo(cluster)))
	router := resource.NewRouter(service.NewUserService(users), service.NewAuthService(users, tokens), service.NewLoadTestService(postgres.NewLoadTestRepo(cluster)), social, tokens, nil)
	request := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), want)
		}
		if want == 400 || want == 404 || want == 500 {
			if w.Header().Get("Content-Type") != "application/json" || w.Body.String() != "null\n" {
				t.Fatalf("%s %s: unexpected error response: content type %q, body %q", method, path, w.Header().Get("Content-Type"), w.Body.String())
			}
		}
		return w.Body.String()
	}
	revision := func(user uuid.UUID, want int) {
		t.Helper()
		var got int
		err := db.QueryRowContext(ctx, `SELECT revision FROM feed_rebuild_queue WHERE user_id=$1`, user).Scan(&got)
		if errorsIsNoRows(err) && want == 0 {
			return
		}
		if err != nil || got != want {
			t.Fatalf("revision for %s = %d, %v; want %d", user, got, err, want)
		}
	}
	request("PUT", "/friend/set/"+bob.String(), "", "", 401)
	request("PUT", "/friend/set/not-a-uuid", aliceToken.String(), "", 400)
	request("PUT", "/friend/set/"+alice.String(), aliceToken.String(), "", 400)
	request("PUT", "/friend/set/"+uuid.NewString(), aliceToken.String(), "", 404)
	request("PUT", "/friend/set/"+bob.String(), aliceToken.String(), "", 200)
	request("PUT", "/friend/set/"+bob.String(), aliceToken.String(), "", 200)
	revision(alice, 1)
	revision(bob, 0)
	request("POST", "/post/create", bobToken.String(), `{}`, 400)
	body := request("POST", "/post/create", bobToken.String(), `{"text":"hello"}`, 200)
	var postID string
	if err := json.NewDecoder(bytes.NewBufferString(body)).Decode(&postID); err != nil {
		t.Fatal(err)
	}
	var eventType string
	var eventPayload []byte
	var publishedAt sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT event_type, payload, published_at FROM outbox_events`).Scan(&eventType, &eventPayload, &publishedAt); err != nil {
		t.Fatal(err)
	}
	var event struct {
		PostID    string `json:"post_id"`
		AuthorID  string `json:"author_id"`
		Text      string `json:"text"`
		CreatedAt string `json:"created_at"`
	}
	if err := json.Unmarshal(eventPayload, &event); err != nil {
		t.Fatal(err)
	}
	if eventType != "post.created" || event.PostID != postID || event.AuthorID != bob.String() || event.Text != "hello" || event.CreatedAt == "" || publishedAt.Valid {
		t.Fatalf("unexpected outbox event: type=%q payload=%s published=%v", eventType, eventPayload, publishedAt)
	}
	outboxRepo := postgres.NewOutboxRepo(cluster)
	var firstAttempt outbox.Event
	processed, err := outboxRepo.PublishNext(ctx, func(_ context.Context, e outbox.Event) error {
		firstAttempt = e
		return errors.New("broker unavailable")
	})
	if err == nil || processed {
		t.Fatalf("failed publication: processed=%v err=%v", processed, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT published_at FROM outbox_events WHERE id = $1`, firstAttempt.ID).Scan(&publishedAt); err != nil || publishedAt.Valid {
		t.Fatalf("failed event should remain pending: published=%v err=%v", publishedAt, err)
	}
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := outboxRepo.PublishNext(ctx, func(context.Context, outbox.Event) error {
			close(locked)
			<-release
			return errors.New("simulated failure")
		})
		done <- err
	}()
	<-locked
	processed, err = outboxRepo.PublishNext(ctx, func(context.Context, outbox.Event) error {
		t.Error("another publisher selected a locked event")
		return nil
	})
	close(release)
	if lockErr := <-done; lockErr == nil {
		t.Error("expected simulated failure")
	}
	if err != nil || processed {
		t.Fatalf("locked event: processed=%v err=%v", processed, err)
	}
	processed, err = outboxRepo.PublishNext(ctx, func(_ context.Context, e outbox.Event) error {
		if e.ID != firstAttempt.ID || e.Type != eventType || !bytes.Equal(e.Payload, eventPayload) {
			t.Errorf("retry changed event: %+v", e)
		}
		return nil
	})
	if err != nil || !processed {
		t.Fatalf("retry: processed=%v err=%v", processed, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT published_at FROM outbox_events WHERE id = $1`, firstAttempt.ID).Scan(&publishedAt); err != nil || !publishedAt.Valid {
		t.Fatalf("confirmed event should be marked published: published=%v err=%v", publishedAt, err)
	}
	processed, err = outboxRepo.PublishNext(ctx, func(context.Context, outbox.Event) error { t.Error("published event selected again"); return nil })
	if err != nil || processed {
		t.Fatalf("empty outbox: processed=%v err=%v", processed, err)
	}
	revision(alice, 1)
	// Reject an outbox write after the post has been inserted.
	if _, err := db.ExecContext(ctx, `ALTER TABLE outbox_events ADD CONSTRAINT reject_new_events CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	request("POST", "/post/create", bobToken.String(), `{"text":"must roll back"}`, 500)
	var postCount, eventCount int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM posts), (SELECT count(*) FROM outbox_events)`).Scan(&postCount, &eventCount); err != nil {
		t.Fatal(err)
	}
	if postCount != 1 || eventCount != 1 {
		t.Fatalf("after failed outbox write: posts=%d events=%d, want 1 each", postCount, eventCount)
	}
	revision(alice, 1)
	if _, err := db.ExecContext(ctx, `ALTER TABLE outbox_events DROP CONSTRAINT reject_new_events`); err != nil {
		t.Fatal(err)
	}
	got := request("GET", "/post/get/"+postID, "", "", 200)
	var post struct {
		ID     string `json:"id"`
		Text   string `json:"text"`
		Author string `json:"author_user_id"`
	}
	if err := json.Unmarshal([]byte(got), &post); err != nil || post.ID != postID || post.Text != "hello" || post.Author != bob.String() {
		t.Fatalf("unexpected post: %s, %v", got, err)
	}
	request("PUT", "/post/update", aliceToken.String(), fmt.Sprintf(`{"id":%q,"text":"wrong"}`, postID), 404)
	request("PUT", "/post/delete/"+postID, aliceToken.String(), "", 404)
	revision(alice, 1)
	// A durable-invalidation enqueue failure must roll back the post mutation too.
	if _, err := db.ExecContext(ctx, `UPDATE feed_rebuild_queue SET revision = 9223372036854775807 WHERE user_id = $1`, alice); err != nil {
		t.Fatal(err)
	}
	request("PUT", "/post/update", bobToken.String(), fmt.Sprintf(`{"id":%q,"text":"rolled back"}`, postID), 500)
	var storedText string
	if err := db.QueryRowContext(ctx, `SELECT text FROM posts WHERE id = $1`, postID).Scan(&storedText); err != nil || storedText != "hello" {
		t.Fatalf("post after failed queue update: %q, %v", storedText, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE feed_rebuild_queue SET revision = 1 WHERE user_id = $1`, alice); err != nil {
		t.Fatal(err)
	}
	request("PUT", "/post/update", bobToken.String(), fmt.Sprintf(`{"id":%q,"text":"updated"}`, postID), 200)
	revision(alice, 2)
	request("PUT", "/post/delete/"+postID, bobToken.String(), "", 200)
	revision(alice, 3)
	request("GET", "/post/get/"+postID, "", "", 404)
	request("PUT", "/friend/delete/"+bob.String(), aliceToken.String(), "", 200)
	request("PUT", "/friend/delete/"+bob.String(), aliceToken.String(), "", 200)
	revision(alice, 4)
	request("POST", "/post/create", bobToken.String(), `{"text":"after removal"}`, 200)
	revision(alice, 4)
	// This URL must point to an isolated broker: the test consumes feed.jobs.
	if amqpURL := os.Getenv("TEST_OUTBOX_E2E_AMQP_URL"); amqpURL != "" {
		processed, err := outboxRepo.PublishNext(ctx, broker.NewPublisher(amqpURL).Publish)
		if err != nil || !processed {
			t.Fatalf("publish to RabbitMQ: processed=%v err=%v", processed, err)
		}
		conn, err := amqp.Dial(amqpURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		defer ch.Close()
		message, ok, err := ch.Get(broker.JobsQueue, false)
		if err != nil || !ok {
			t.Fatalf("get published event: ok=%v err=%v", ok, err)
		}
		var payload struct {
			Text     string `json:"text"`
			AuthorID string `json:"author_id"`
		}
		if err := json.Unmarshal(message.Body, &payload); err != nil || payload.Text != "after removal" || payload.AuthorID != bob.String() {
			t.Fatalf("unexpected published payload: %s, err=%v", message.Body, err)
		}
		if err := message.Ack(false); err != nil {
			t.Fatal(err)
		}
		var published bool
		if err := db.QueryRowContext(ctx, `SELECT published_at IS NOT NULL FROM outbox_events WHERE id = $1`, message.MessageId).Scan(&published); err != nil || !published {
			t.Fatalf("published event not marked: published=%v err=%v", published, err)
		}
	}

	request("POST", "/dialog/"+bob.String()+"/send", "", `{"text":"unauthorized"}`, 401)
	request("POST", "/dialog/"+bob.String()+"/send", aliceToken.String(), `{}`, 400)
	request("POST", "/dialog/"+uuid.NewString()+"/send", aliceToken.String(), `{"text":"missing"}`, 404)
	request("POST", "/dialog/"+alice.String()+"/send", bobToken.String(), `{"text":"first"}`, 200)
	request("POST", "/dialog/"+alice.String()+"/send", bobToken.String(), `{"text":"second"}`, 200)
	request("POST", "/dialog/"+alice.String()+"/send", bobToken.String(), `{"text":"third"}`, 200)
	request("GET", "/dialog/"+bob.String()+"/list?limit=0", aliceToken.String(), "", 400)
	request("GET", "/dialog/"+bob.String()+"/list?cursor=invalid", aliceToken.String(), "", 400)
	firstPage := request("GET", "/dialog/"+bob.String()+"/list?limit=2", aliceToken.String(), "", 200)
	var first struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(firstPage), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 2 || first.Items[0].Text != "first" || first.Items[1].Text != "second" || first.NextCursor == "" {
		t.Fatalf("unexpected first dialog page: %s", firstPage)
	}
	secondPage := request("GET", "/dialog/"+bob.String()+"/list?limit=2&cursor="+url.QueryEscape(first.NextCursor), aliceToken.String(), "", 200)
	var second struct {
		Items []struct {
			Text string `json:"text"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(secondPage), &second); err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.Items[0].Text != "third" || second.NextCursor != nil {
		t.Fatalf("unexpected second dialog page: %s", secondPage)
	}
	if amqpURL := os.Getenv("TEST_FEED_AMQP_URL"); amqpURL != "" {
		redisURL := os.Getenv("TEST_FEED_REDIS_URL")
		if redisURL == "" {
			redis := miniredis.RunT(t)
			redisURL = "redis://" + redis.Addr()
		}
		feedCache, err := cache.NewFeedCache(redisURL)
		if err != nil {
			t.Fatal(err)
		}
		defer feedCache.Close()
		repo := postgres.NewSocialRepo(cluster)
		feeds := service.NewFeedService(repo, feedCache)
		if err := repo.SetFriend(ctx, alice, bob); err != nil {
			t.Fatal(err)
		}
		if err := feeds.RebuildUser(ctx, alice); err != nil {
			t.Fatal(err)
		}
		if err := feeds.RebuildUser(ctx, bob); err != nil {
			t.Fatal(err)
		}
		wsHub := broker.NewNotificationHub(amqpURL)
		defer wsHub.Close()
		feedSocial := service.NewSocialService(repo, feeds).WithDialogs(service.NewDialogService(postgres.NewDialogRepo(cluster)))
		wsRouter := resource.NewRouter(service.NewUserService(users), service.NewAuthService(users, tokens), service.NewLoadTestService(postgres.NewLoadTestRepo(cluster)), feedSocial, tokens, handler.NewFeedWebSocket(wsHub))
		wsServer := httptest.NewServer(wsRouter)
		defer wsServer.Close()
		wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http") + "/post/feed/posted"
		expiredToken, revokedToken := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO auth_tokens (token, user_id, expires_at, is_revoked)
			VALUES ($1,$3,now()-interval '1 second',false),($2,$3,now()+interval '1 hour',true)`, expiredToken, revokedToken, alice); err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{"invalid", uuid.NewString(), expiredToken.String(), revokedToken.String()} {
			conn, response, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
			if conn != nil {
				conn.CloseNow()
			}
			if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("invalid or inactive WebSocket token: response=%v err=%v", response, err)
			}
		}
		ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + aliceToken.String()}}})
		if err != nil {
			t.Fatal(err)
		}
		defer ws.CloseNow()
		var registered dto.RegisterResponse
		if err := json.Unmarshal([]byte(request("POST", "/user/register", "", `{"first_name":"Carol","second_name":"Test","password":"secret"}`, 200)), &registered); err != nil {
			t.Fatal(err)
		}
		carol, err := uuid.Parse(registered.UserID)
		if err != nil {
			t.Fatal(err)
		}
		var loggedIn dto.LoginResponse
		loginBody := fmt.Sprintf(`{"id":%q,"password":"secret"}`, carol.String())
		if err := json.Unmarshal([]byte(request("POST", "/login", "", loginBody, 200)), &loggedIn); err != nil {
			t.Fatal(err)
		}
		carolToken, err := uuid.Parse(loggedIn.Token)
		if err != nil {
			t.Fatal(err)
		}
		carolWS, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + carolToken.String()}}})
		if err != nil {
			t.Fatal(err)
		}
		defer carolWS.CloseNow()
		var newPost uuid.UUID
		if err := json.Unmarshal([]byte(request("POST", "/post/create", bobToken.String(), `{"text":"async post"}`, 200)), &newPost); err != nil {
			t.Fatal(err)
		}
		workerCtx, cancel := context.WithCancel(ctx)
		notifier := broker.NewPublisher(amqpURL)
		conn, err := amqp.Dial(amqpURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		defer ch.Close()
		if err := broker.Initialize(amqpURL); err != nil {
			t.Fatal(err)
		}
		aliceQueue, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		bobQueue, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range []struct {
			queue string
			user  uuid.UUID
		}{{aliceQueue.Name, alice}, {bobQueue.Name, bob}} {
			if err := ch.QueueBind(binding.queue, binding.user.String(), broker.NotificationsExchange, false, nil); err != nil {
				t.Fatal(err)
			}
		}
		stopped := make(chan struct{})
		publisherStopped := make(chan struct{})
		go func() {
			defer close(stopped)
			broker.RunConsumer(workerCtx, amqpURL, func(ctx context.Context, payload []byte) error { return feeds.MaterializePost(ctx, payload, notifier) }, func(err error) { t.Logf("consumer: %v", err) })
		}()
		defer func() { cancel(); <-stopped; <-publisherStopped }()
		publisher := broker.NewPublisher(amqpURL)
		go func() {
			defer close(publisherStopped)
			outbox.NewWorker(outboxRepo, publisher).Run(workerCtx, func(err error) { t.Logf("publisher: %v", err) })
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			posts, err := feedCache.Get(ctx, alice, 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(posts) > 0 && posts[0].ID == newPost {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("post not materialized: %+v", posts)
			}
			time.Sleep(20 * time.Millisecond)
		}
		posts, err := feedCache.Get(ctx, bob, 0, 10)
		if err != nil || len(posts) != 0 {
			t.Fatalf("non-follower feed: %+v, %v", posts, err)
		}
		notificationDeadline := time.Now().Add(10 * time.Second)
		for {
			message, ok, err := ch.Get(aliceQueue.Name, true)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				if time.Now().After(notificationDeadline) {
					t.Fatal("notification not delivered")
				}
				time.Sleep(20 * time.Millisecond)
				continue
			}
			var got dto.PostPosted
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(message.Body, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(message.Body, &fields); err != nil {
				t.Fatal(err)
			}
			if got.PostID == newPost.String() {
				if got.PostText != "async post" || got.AuthorUserID != bob.String() || len(fields) != 3 || message.RoutingKey != alice.String() {
					t.Fatalf("unexpected notification: %s routing=%s", message.Body, message.RoutingKey)
				}
				break
			}
		}
		if msg, ok, err := ch.Get(bobQueue.Name, true); err != nil || ok {
			t.Fatalf("non-follower notification: %+v ok=%v err=%v", msg, ok, err)
		}
		wsCtx, cancelWS := context.WithTimeout(ctx, 10*time.Second)
		defer cancelWS()
		for {
			_, body, err := ws.Read(wsCtx)
			if err != nil {
				t.Fatal(err)
			}
			var received dto.PostPosted
			if err := json.Unmarshal(body, &received); err != nil {
				t.Fatal(err)
			}
			if received.PostID == newPost.String() {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(body, &fields); err != nil {
					t.Fatal(err)
				}
				if received.PostText != "async post" || received.AuthorUserID != bob.String() || len(fields) != 3 {
					t.Fatalf("unexpected WebSocket payload: %s", body)
				}
				break
			}
		}
		// A non-friend must not get Bob's post. Send a separate targeted event
		// afterwards to prove Carol's WebSocket remained active.
		type wsReadResult struct {
			body []byte
			err  error
		}
		carolRead := make(chan wsReadResult, 1)
		go func() {
			readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, body, err := carolWS.Read(readCtx)
			carolRead <- wsReadResult{body, err}
		}()
		select {
		case got := <-carolRead:
			t.Fatalf("non-friend received event: %s %v", got.body, got.err)
		case <-time.After(200 * time.Millisecond):
		}
		checkPost := dto.PostPosted{PostID: uuid.NewString(), PostText: "connection check", AuthorUserID: alice.String()}
		if err := notifier.NotifyPost(ctx, carol, checkPost); err != nil {
			t.Fatal(err)
		}
		carolResult := <-carolRead
		var carolPost dto.PostPosted
		if carolResult.err != nil || json.Unmarshal(carolResult.body, &carolPost) != nil || carolPost != checkPost {
			t.Fatalf("non-friend connection check: %s %v", carolResult.body, carolResult.err)
		}
		feedRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, wsServer.URL+"/post/feed?offset=0&limit=10", nil)
		if err != nil {
			t.Fatal(err)
		}
		feedRequest.Header.Set("Authorization", "Bearer "+aliceToken.String())
		feedResponse, err := http.DefaultClient.Do(feedRequest)
		if err != nil {
			t.Fatal(err)
		}
		defer feedResponse.Body.Close()
		var feed []dto.PostResponse
		if err := json.NewDecoder(feedResponse.Body).Decode(&feed); err != nil || feedResponse.StatusCode != http.StatusOK || len(feed) == 0 || feed[0].ID != newPost.String() {
			t.Fatalf("REST feed after event: status=%d feed=%+v err=%v", feedResponse.StatusCode, feed, err)
		}
		cancel()
		<-stopped
		<-publisherStopped
		payload := []byte(fmt.Sprintf(`{"post_id":%q,"author_id":%q}`, newPost, bob))
		errNotification := errors.New("notification unavailable")
		failNotifier := notificationFunc(func(_ context.Context, user uuid.UUID, event dto.PostPosted) error {
			if user != alice || event.PostID != newPost.String() {
				t.Errorf("unexpected notification: %s %+v", user, event)
			}
			return errNotification
		})
		if err := feeds.MaterializePost(ctx, payload, failNotifier); !errors.Is(err, errNotification) {
			t.Fatalf("notification failure was not propagated: %v", err)
		}
		if err := feeds.MaterializePost(ctx, payload, notifier); err != nil {
			t.Fatal(err)
		}
		posts, err = feedCache.Get(ctx, alice, 0, 10)
		if err != nil || len(posts) != 2 {
			t.Fatalf("duplicate delivery: %+v, %v", posts, err)
		}
		// Hold a rebuild's user lock with an old snapshot while an event arrives.
		// The event must wait and apply after that snapshot is installed.
		lockedFeed := make(chan []postgres.Post, 1)
		releaseFeed := make(chan struct{})
		rebuildDone := make(chan error, 1)
		go func() {
			rebuildDone <- repo.WithFeedLock(ctx, alice, func(tx *sql.Tx) error {
				snapshot, err := repo.FeedPosts(ctx, tx, alice, cache.MaxFeedItems)
				if err != nil {
					close(lockedFeed)
					return err
				}
				lockedFeed <- snapshot
				<-releaseFeed
				return feedCache.Rebuild(ctx, alice, snapshot)
			})
		}()
		if _, ok := <-lockedFeed; !ok {
			t.Fatal(<-rebuildDone)
		}
		racePost, err := repo.CreatePost(ctx, bob, "concurrent post")
		if err != nil {
			close(releaseFeed)
			t.Fatal(err)
		}
		racePayload := []byte(fmt.Sprintf(`{"post_id":%q,"author_id":%q}`, racePost, bob))
		materialized := make(chan error, 1)
		go func() { materialized <- feeds.MaterializePost(ctx, racePayload, notifier) }()
		select {
		case err := <-materialized:
			close(releaseFeed)
			t.Fatalf("materialization bypassed rebuild lock: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(releaseFeed)
		if err := <-rebuildDone; err != nil {
			t.Fatal(err)
		}
		if err := <-materialized; err != nil {
			t.Fatal(err)
		}
		posts, err = feedCache.Get(ctx, alice, 0, 10)
		if err != nil || len(posts) != 3 || posts[0].ID != racePost {
			t.Fatalf("concurrent rebuild: %+v, %v", posts, err)
		}
		if err := repo.DeletePost(ctx, bob, racePost); err != nil {
			t.Fatal(err)
		}
		if err := feeds.RebuildUser(ctx, alice); err != nil {
			t.Fatal(err)
		}
		if err := repo.DeletePost(ctx, bob, newPost); err != nil {
			t.Fatal(err)
		}
		if err := feeds.RebuildUser(ctx, alice); err != nil {
			t.Fatal(err)
		}
		unexpectedNotification := notificationFunc(func(_ context.Context, user uuid.UUID, event dto.PostPosted) error {
			t.Errorf("unexpected notification to %s for %+v", user, event)
			return nil
		})
		if err := feeds.MaterializePost(ctx, payload, unexpectedNotification); err != nil {
			t.Fatal(err)
		}
		posts, err = feedCache.Get(ctx, alice, 0, 10)
		if err != nil || len(posts) != 1 {
			t.Fatalf("deleted post restored: %+v, %v", posts, err)
		}
		remainingPost, err := repo.CreatePost(ctx, bob, "still exists")
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.DeleteFriend(ctx, alice, bob); err != nil {
			t.Fatal(err)
		}
		if err := feeds.RebuildUser(ctx, alice); err != nil {
			t.Fatal(err)
		}
		payload = []byte(fmt.Sprintf(`{"post_id":%q,"author_id":%q}`, remainingPost, bob))
		if err := feeds.MaterializePost(ctx, payload, unexpectedNotification); err != nil {
			t.Fatal(err)
		}
		posts, err = feedCache.Get(ctx, alice, 0, 10)
		if err != nil || len(posts) != 0 {
			t.Fatalf("removed friendship: %+v, %v", posts, err)
		}
	}
}

func errorsIsNoRows(err error) bool { return err == sql.ErrNoRows }

type notificationFunc func(context.Context, uuid.UUID, dto.PostPosted) error

func (f notificationFunc) NotifyPost(ctx context.Context, user uuid.UUID, post dto.PostPosted) error {
	return f(ctx, user, post)
}
