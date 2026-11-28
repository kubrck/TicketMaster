package services

import (
	"context"
	"errors"
	"os"
	"testing"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/repository"
)

// TestDeleteEventProtectsSoldTickets: deleting an event with a sold ticket must be
// refused unless forced, because the cascade would erase the customer's purchase.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run DeleteEvent -v
func TestDeleteEventProtectsSoldTickets(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	cfg := &config.Config{Database: config.DatabaseConfig{URL: dsn}}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	buyerIDs, eventID := seedRaceEvent(t, database.DB, 1)
	if _, err := database.DB.Exec(`
		INSERT INTO bookings (user_id, event_id, seat_id, status, total_amount, purchased_at, expires_at)
		SELECT $1, $2, id, 'purchased', 10, now(), now() FROM seats WHERE event_id = $2 AND seat_number = 'R1-S1'`,
		buyerIDs[0], eventID); err != nil {
		t.Fatalf("seed purchase: %v", err)
	}

	svc := NewEventService(repository.NewEventRepository(), repository.NewVenueRepository(), repository.NewSeatRepository(), nil, cfg)
	ctx := context.Background()

	sold, err := svc.DeleteEvent(ctx, eventID, false)
	if !errors.Is(err, ErrEventHasSales) || sold != 1 {
		t.Fatalf("delete without force: got sold=%d err=%v, want sold=1 ErrEventHasSales", sold, err)
	}
	var stillThere int
	mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM bookings WHERE event_id = $1`, eventID), &stillThere)
	if stillThere != 1 {
		t.Fatalf("refused delete must keep the purchase, bookings left = %d", stillThere)
	}

	if _, err := svc.DeleteEvent(ctx, eventID, true); err != nil {
		t.Fatalf("forced delete: %v", err)
	}
	var events, bookings int
	mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM events WHERE id = $1`, eventID), &events)
	mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM bookings WHERE event_id = $1`, eventID), &bookings)
	if events != 0 || bookings != 0 {
		t.Fatalf("after forced delete: events=%d bookings=%d, want 0 and 0", events, bookings)
	}

	if _, err := svc.DeleteEvent(ctx, eventID, false); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("second delete: got %v, want ErrEventNotFound", err)
	}
}
