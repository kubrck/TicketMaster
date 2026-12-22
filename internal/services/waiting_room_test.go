package services

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Run: TEST_REDIS_URL=redis://localhost:6379 go test ./internal/services -run WaitingRoom -race -v
func newTestWaitingRoom(t *testing.T, event *models.Event) *WaitingRoomService {
	t.Helper()
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	t.Cleanup(func() {
		for _, name := range []string{"line", "seen", "inside", "next"} {
			client.Del(context.Background(), waitingRoomKey(event.ID, name))
		}
		client.Close()
	})
	return NewWaitingRoomService(client, func(context.Context, uuid.UUID) (*models.Event, error) { return event, nil })
}

// TestWaitingRoomOrder follows a line in front of a room for one: strictly in order, and each way
// of making room (reserving, leaving, running out of time, closing the page) moves it on.
func TestWaitingRoomOrder(t *testing.T) {
	event := &models.Event{ID: uuid.New(), WaitingRoomSize: 1}
	room := newTestWaitingRoom(t, event)
	ctx := context.Background()
	users := make([]uuid.UUID, 5)
	for i := range users {
		users[i] = uuid.New()
	}
	check := func(step string, user int, admitted bool, position, length int) {
		t.Helper()
		got, err := room.CheckIn(ctx, users[user], event.ID)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got.Admitted != admitted || got.Position != position || got.Length != length || (got.ExpiresAt != nil) != admitted {
			t.Fatalf("%s: user %d got %+v, want admitted %v, position %d of %d", step, user, got, admitted, position, length)
		}
		if may := room.MayReserve(ctx, users[user], event.ID); may != admitted {
			t.Fatalf("%s: user %d may reserve: %v, want %v", step, user, may, admitted)
		}
	}

	check("room is empty", 0, true, 0, 0)
	check("room is full", 1, false, 1, 1)
	check("room is full", 2, false, 2, 2)
	check("room is full", 3, false, 3, 3)
	check("checking in again keeps the place", 1, false, 1, 3)
	check("checking in again keeps the pass", 0, true, 0, 0)

	room.EndPass(ctx, users[0], event.ID)
	check("a free place is not for the second in line", 2, false, 2, 3)
	check("a free place is for the first in line", 1, true, 0, 0)

	if err := room.Leave(ctx, users[1], event.ID); err != nil {
		t.Fatal(err)
	}
	if err := room.Leave(ctx, users[2], event.ID); err != nil {
		t.Fatal(err)
	}
	room.passTTL = 50 * time.Millisecond
	check("two left", 3, true, 0, 0)
	check("two left", 4, false, 1, 1)
	time.Sleep(60 * time.Millisecond)
	if room.MayReserve(ctx, users[3], event.ID) {
		t.Fatal("a pass that ran out still works")
	}
	check("the pass ran out: to the end of the line", 3, false, 2, 2)

	// User 4, first in line, closed the page.
	time.Sleep(60 * time.Millisecond)
	check("still here", 3, false, 2, 2)
	room.noShow = 50 * time.Millisecond
	check("the first in line is gone", 3, true, 0, 0)

	event.WaitingRoomSize = 0
	if got, err := room.CheckIn(ctx, users[2], event.ID); err != nil || !got.Admitted || !room.MayReserve(ctx, users[2], event.ID) {
		t.Fatalf("waiting room turned off: %+v, %v", got, err)
	}
}

// TestWaitingRoomCrowd: 200 people arrive at once and keep checking in. There are never more
// inside than allowed, and everyone gets a turn.
func TestWaitingRoomCrowd(t *testing.T) {
	const crowd, size = 200, 10
	event := &models.Event{ID: uuid.New(), WaitingRoomSize: size}
	room := newTestWaitingRoom(t, event)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var mu sync.Mutex
	inside, most, served := 0, 0, 0
	var wg sync.WaitGroup
	for range crowd {
		wg.Go(func() {
			user := uuid.New()
			for {
				status, err := room.CheckIn(ctx, user, event.ID)
				if err != nil || ctx.Err() != nil {
					t.Errorf("never got a turn: %v", err)
					return
				}
				if status.Admitted {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			mu.Lock()
			inside++
			most = max(most, inside)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			inside--
			served++
			mu.Unlock()
			room.EndPass(ctx, user, event.ID)
		})
	}
	wg.Wait()
	if served != crowd || most > size {
		t.Fatalf("served %d of %d, at most %d inside at once, limit %d", served, crowd, most, size)
	}
	t.Logf("served %d, at most %d inside at once", served, most)
}

// TestWaitingRoomRedisDown: an outage must not stop the sale; Postgres still prevents double-booking.
func TestWaitingRoomRedisDown(t *testing.T) {
	event := &models.Event{ID: uuid.New(), WaitingRoomSize: 1}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer client.Close()
	room := NewWaitingRoomService(client, func(context.Context, uuid.UUID) (*models.Event, error) { return event, nil })
	got, err := room.CheckIn(context.Background(), uuid.New(), event.ID)
	if err != nil || !got.Admitted || !room.MayReserve(context.Background(), uuid.New(), event.ID) {
		t.Fatalf("got %+v, %v; want everyone let in", got, err)
	}
}
