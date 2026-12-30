package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TestSeatMapCache: a crowd shares one short-lived copy of the seat map, and anyone who must see
// their own change skips it.
// Run: TEST_DATABASE_URL=postgres://... TEST_REDIS_URL=redis://localhost:6379 go test ./internal/services -run SeatMapCache -v
func TestSeatMapCache(t *testing.T) {
	dsn, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL not set")
	}
	cfg := &config.Config{Database: config.DatabaseConfig{URL: dsn}}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	_, eventID := seedRaceEvent(t, database.DB, 1)
	ctx := context.Background()
	key := seatMapCacheKeyPrefix + eventID.String()
	t.Cleanup(func() { client.Del(ctx, key); client.Close() })

	svc := NewEventService(repository.NewEventRepository(), repository.NewVenueRepository(), repository.NewSeatRepository(), client, cfg)
	available := func(ctx context.Context, filter string) (count, listed int) {
		t.Helper()
		got, err := svc.GetEventSeats(ctx, eventID, filter)
		if err != nil {
			t.Fatal(err)
		}
		return got.Summary.Available, len(got.Seats)
	}

	if count, _ := available(ctx, ""); count != 2 {
		t.Fatalf("first load: %d available, want 2", count)
	}
	if ttl := client.PTTL(ctx, key).Val(); ttl <= 0 || ttl > seatMapCacheTTL {
		t.Fatalf("copy expires in %v, want at most %v", ttl, seatMapCacheTTL)
	}

	// A copy that differs from the database shows which of the two answered.
	seats, err := svc.seatRepo.FindByEventID(ctx, eventID)
	if err != nil {
		t.Fatal(err)
	}
	seats[0].Status = models.SeatStatusSold
	data, _ := json.Marshal(seats)
	client.Set(ctx, key, data, 0)
	if count, listed := available(ctx, "sold"); count != 1 || listed != 1 {
		t.Fatalf("with a copy: %d available, %d sold listed, want 1 and 1 from the copy", count, listed)
	}
	if count, _ := available(database.WithReadPrimarySeats(ctx), ""); count != 2 {
		t.Fatalf("read-your-writes: %d available, want 2 from the database", count)
	}

	if _, err := svc.GetEventSeats(ctx, uuid.New(), ""); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("unknown event: %v, want ErrEventNotFound", err)
	}
}
