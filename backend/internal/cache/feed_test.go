package cache

import (
	"context"
	"testing"
	"time"

	"github.com/UnfriendlyMonkey/hsn/internal/storage/postgres"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
)

func TestFeedCacheReturnsNewestPostsAndPaginates(t *testing.T) {
	server := miniredis.RunT(t)
	cache, err := NewFeedCache("redis://" + server.Addr() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	user := uuid.New()
	base := time.Now().UTC().Truncate(time.Microsecond)
	posts := []postgres.Post{
		{ID: uuid.New(), AuthorID: uuid.New(), Text: "old", CreatedAt: base},
		{ID: uuid.New(), AuthorID: uuid.New(), Text: "new", CreatedAt: base.Add(time.Second)},
	}
	if err := cache.Rebuild(context.Background(), user, posts); err != nil {
		t.Fatal(err)
	}

	got, err := cache.Get(context.Background(), user, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != posts[0].ID || got[0].Text != "old" {
		t.Fatalf("page = %#v, want old post", got)
	}
}

func TestFeedCacheMarksEmptyFeedAsReady(t *testing.T) {
	server := miniredis.RunT(t)
	cache, err := NewFeedCache("redis://" + server.Addr() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	if err := cache.Rebuild(context.Background(), uuid.New(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestFeedCacheKeepsAtMostThousandPosts(t *testing.T) {
	server := miniredis.RunT(t)
	cache, err := NewFeedCache("redis://" + server.Addr() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	base := time.Now().UTC().Truncate(time.Microsecond)
	posts := make([]postgres.Post, MaxFeedItems+1)
	for i := range posts {
		posts[i] = postgres.Post{ID: uuid.New(), AuthorID: uuid.New(), CreatedAt: base.Add(time.Duration(MaxFeedItems-i) * time.Microsecond)}
	}
	user := uuid.New()
	if err := cache.Rebuild(context.Background(), user, posts); err != nil {
		t.Fatal(err)
	}
	last, err := cache.Get(context.Background(), user, MaxFeedItems-1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(last) != 1 || last[0].ID != posts[MaxFeedItems-1].ID {
		t.Fatalf("last cached post = %#v, want post %d", last, MaxFeedItems-1)
	}
	extra, err := cache.Get(context.Background(), user, MaxFeedItems, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(extra) != 0 {
		t.Fatalf("cache returned %d post(s) past its limit", len(extra))
	}
}

func TestFeedCacheIncrementalUpdates(t *testing.T) {
	server := miniredis.RunT(t)
	c, err := NewFeedCache("redis://" + server.Addr() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	user := uuid.New()
	post := postgres.Post{ID: uuid.New(), AuthorID: uuid.New(), Text: "old", CreatedAt: time.Now().UTC()}
	if err := c.AddIfReady(ctx, user, post); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, user, 0, 10); err != ErrFeedNotReady {
		t.Fatalf("cold cache: %v", err)
	}
	if err := c.client.Set(ctx, feedReadyKey(user), "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.AddIfReady(ctx, user, post); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, user, 0, 10); err != ErrFeedNotReady {
		t.Fatalf("legacy cache: %v", err)
	}
	if exists, err := c.client.Exists(ctx, feedKey(user), feedPostsKey(user)).Result(); err != nil || exists != 0 {
		t.Fatalf("legacy cache was modified: keys=%d err=%v", exists, err)
	}
	if err := c.Rebuild(ctx, user, []postgres.Post{post}); err != nil {
		t.Fatal(err)
	}
	post.Text = "updated"
	for i := 0; i < 2; i++ {
		if err := c.AddIfReady(ctx, user, post); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Get(ctx, user, 0, 10)
	if err != nil || len(got) != 1 || got[0].Text != "updated" {
		t.Fatalf("posts=%+v err=%v", got, err)
	}
}

func TestIncrementalFeedTrimsOldPosts(t *testing.T) {
	server := miniredis.RunT(t)
	c, err := NewFeedCache("redis://" + server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	user := uuid.New()
	base := time.Now().UTC().Truncate(time.Microsecond)
	posts := make([]postgres.Post, MaxFeedItems)
	for i := range posts {
		posts[i] = postgres.Post{ID: uuid.New(), AuthorID: uuid.New(), CreatedAt: base.Add(time.Duration(i) * time.Microsecond)}
	}
	if err := c.Rebuild(ctx, user, posts); err != nil {
		t.Fatal(err)
	}
	newPost := postgres.Post{ID: uuid.New(), AuthorID: uuid.New(), CreatedAt: base.Add(MaxFeedItems * time.Microsecond)}
	if err := c.AddIfReady(ctx, user, newPost); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, user, MaxFeedItems-1, 2)
	if err != nil || len(got) != 1 || got[0].ID != posts[1].ID {
		t.Fatalf("oldest page=%+v err=%v", got, err)
	}
	if count, err := c.client.HLen(ctx, feedPostsKey(user)).Result(); err != nil || count != MaxFeedItems {
		t.Fatalf("index count=%d err=%v", count, err)
	}
}
