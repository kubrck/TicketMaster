package services

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
)

// TestWaitlistOrder follows one seat pair down the line: cancelling, then an offer running out,
// each passes the seat on, and it only goes back on sale once nobody is waiting.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run Waitlist -race -v
func TestWaitlistOrder(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	users, eventID := seedRaceEvent(t, database.DB, 4)
	svc := NewBookingService(repository.NewBookingRepository(), cfg, nil, &fakeGateway{status: PaymentPending})
	waitlist := NewWaitlistService(repository.NewWaitlistRepository())
	// check compares a user's place in line and whether they are being offered a seat.
	check := func(step string, user, position, length int, offered bool) {
		t.Helper()
		got, err := waitlist.Status(users[user], eventID)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got.Position != position || got.Length != length || (got.Offer != nil) != offered {
			t.Fatalf("%s: user %d got %+v, want position %d of %d, offered %v", step, user, got, position, length, offered)
		}
	}
	offerOf := func(user int) (id uuid.UUID) {
		t.Helper()
		mustScan(t, database.DB.QueryRow(`SELECT id FROM bookings WHERE user_id = $1 AND status = 'reserved' AND from_waitlist`, users[user]), &id)
		return id
	}

	if _, err := waitlist.Join(users[1], eventID); !errors.Is(err, ErrSeatsAvailable) {
		t.Fatalf("join while seats are free: %v", err)
	}
	if _, err := waitlist.Join(users[1], uuid.New()); !errors.Is(err, ErrEventNotFound) {
		t.Fatalf("join unknown event: %v", err)
	}
	both, err := svc.BulkReserve(ctx, users[0], &models.BulkReserveRequest{EventID: eventID, SeatNumbers: []string{"R1-S1", "R1-S2"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitlist.Join(users[0], eventID); !errors.Is(err, ErrAlreadyHolding) {
		t.Fatalf("join while holding: %v", err)
	}
	for _, u := range []int{1, 2, 3, 1} { // user 1 joining again keeps first place
		if _, err := waitlist.Join(users[u], eventID); err != nil {
			t.Fatalf("join: %v", err)
		}
	}
	check("joined", 1, 1, 3, false)
	check("joined", 3, 3, 3, false)

	if err := svc.CancelBooking(ctx, users[0], both[0].ID); err != nil {
		t.Fatal(err)
	}
	check("two seats back", 1, 0, 1, true)
	check("two seats back", 2, 0, 1, true)
	check("two seats back", 3, 1, 1, false)

	// User 1 doesn't pay in time: the seat moves on to user 3.
	unpaid := offerOf(1)
	if _, err := database.DB.Exec(`UPDATE bookings SET expires_at = now() - interval '1 day' WHERE id = $1`, unpaid); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReleaseExpiredBookingByID(ctx, unpaid); err != nil {
		t.Fatal(err)
	}
	check("offer ran out", 1, 0, 0, false)
	if _, err := svc.StartPayment(ctx, users[1], unpaid); !errors.Is(err, ErrBookingExpired) {
		t.Fatalf("paying after the hold ran out: %v", err)
	}
	check("offer ran out", 3, 0, 0, true)

	// Nobody is waiting any more: the seat goes back on sale.
	if err := svc.CancelBooking(ctx, users[3], offerOf(3)); err != nil {
		t.Fatal(err)
	}
	var free int
	mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM seats WHERE event_id = $1 AND status = 'available'`, eventID), &free)
	if free != 1 {
		t.Fatalf("%d seats on sale, want 1", free)
	}
	// Once every seat is paid for, none can come back.
	if _, err := database.DB.Exec(`UPDATE seats SET status = 'sold' WHERE event_id = $1`, eventID); err != nil {
		t.Fatal(err)
	}
	if _, err := waitlist.Join(users[3], eventID); !errors.Is(err, ErrSoldOut) {
		t.Errorf("join when sold out: %v", err)
	}
	if err := waitlist.Leave(users[1], eventID); err != nil {
		t.Errorf("leaving when not in line: %v", err)
	}
}

// TestWaitlistRace releases every seat at once while more people join and others try to grab the
// seats directly. The first in line must get one seat each, and nobody else any.
func TestWaitlistRace(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	const seats, late = 10, 10
	waiting := seats + 5 // more than can be served
	users, eventID := seedRaceEvent(t, database.DB, seats+waiting+late)
	holders, line, latecomers := users[:seats], users[seats:seats+waiting], users[seats+waiting:]
	addSeats(t, eventID, seats)
	svc := NewBookingService(repository.NewBookingRepository(), cfg, nil, &fakeGateway{status: PaymentPending})
	waitlist := NewWaitlistService(repository.NewWaitlistRepository())

	held := make([]*models.Booking, seats)
	for i := range held {
		var err error
		if held[i], err = svc.ReserveSeat(ctx, holders[i], &models.ReserveSeatRequest{EventID: eventID, SeatNumber: fmt.Sprintf("R1-S%d", i+1)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range line {
		if _, err := waitlist.Join(u, eventID); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for i := range held {
		wg.Go(func() {
			if err := svc.CancelBooking(ctx, holders[i], held[i].ID); err != nil {
				t.Errorf("cancel: %v", err)
			}
		})
		wg.Go(func() {
			if _, err := waitlist.Join(latecomers[i], eventID); err != nil {
				t.Errorf("late join: %v", err)
			}
		})
		wg.Go(func() {
			if _, err := svc.ReserveSeat(ctx, latecomers[i], &models.ReserveSeatRequest{EventID: eventID, SeatNumber: fmt.Sprintf("R1-S%d", i+1)}); err == nil {
				t.Errorf("a latecomer took a seat past the line")
			}
		})
	}
	wg.Wait()

	for i, u := range line {
		var got int
		mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM bookings WHERE event_id = $1 AND user_id = $2 AND status = 'reserved'`, eventID, u), &got)
		if want := map[bool]int{true: 1, false: 0}[i < seats]; got != want {
			t.Errorf("person %d in line holds %d seats, want %d", i+1, got, want)
		}
	}
	if got, err := waitlist.Status(line[seats], eventID); err != nil || got.Position != 1 || got.Length != 5+late {
		t.Errorf("next in line: %+v, %v; want first of %d", got, err, 5+late)
	}
}

// TestWaitlistJoinDuringRelease: someone joining at the moment the last hold ends is either
// offered the seat or told to reserve it, never left waiting while the seat is on sale.
func TestWaitlistJoinDuringRelease(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	svc := NewBookingService(repository.NewBookingRepository(), cfg, nil, &fakeGateway{status: PaymentPending})
	waitlist := NewWaitlistService(repository.NewWaitlistRepository())
	for range 20 {
		users, eventID := seedRaceEvent(t, database.DB, 2)
		held, err := svc.BulkReserve(ctx, users[0], &models.BulkReserveRequest{EventID: eventID, SeatNumbers: []string{"R1-S1", "R1-S2"}})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := svc.CancelBooking(ctx, users[0], held[0].ID); err != nil {
				t.Errorf("cancel: %v", err)
			}
		})
		wg.Go(func() {
			if _, err := waitlist.Join(users[1], eventID); err != nil && !errors.Is(err, ErrSeatsAvailable) {
				t.Errorf("join: %v", err)
			}
		})
		wg.Wait()
		if got, err := waitlist.Status(users[1], eventID); err != nil || got.Position != 0 {
			t.Fatalf("still waiting with a seat on sale: %+v, %v", got, err)
		}
	}
}

// TestWaitlistAcrossEvents: two events handing seats to the same people in opposite order must
// not deadlock.
func TestWaitlistAcrossEvents(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	svc := NewBookingService(repository.NewBookingRepository(), cfg, nil, &fakeGateway{status: PaymentPending})
	waitlist := NewWaitlistService(repository.NewWaitlistRepository())
	const seats = 10
	for range 5 {
		users, eventA := seedRaceEvent(t, database.DB, seats+2)
		_, eventB := seedRaceEvent(t, database.DB, 1)
		var numbers []string
		for i := range seats {
			numbers = append(numbers, fmt.Sprintf("R1-S%d", i+1))
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for e, eventID := range []uuid.UUID{eventA, eventB} {
			addSeats(t, eventID, seats)
			held, err := svc.BulkReserve(ctx, users[e], &models.BulkReserveRequest{EventID: eventID, SeatNumbers: numbers})
			if err != nil {
				t.Fatal(err)
			}
			for i := range seats {
				u := users[2+i]
				if e == 1 {
					u = users[1+seats-i]
				}
				if _, err := waitlist.Join(u, eventID); err != nil {
					t.Fatal(err)
				}
			}
			wg.Go(func() {
				<-start
				if err := svc.CancelBooking(ctx, users[e], held[0].ID); err != nil {
					t.Errorf("cancel: %v", err)
				}
			})
		}
		close(start)
		wg.Wait()
	}
}

// addSeats tops a seeded event, which has 2 seats, up to n.
func addSeats(t *testing.T, eventID uuid.UUID, n int) {
	t.Helper()
	if _, err := database.DB.Exec(`
		INSERT INTO seats (event_id, seat_number, row_number, section)
		SELECT $1, 'R1-S' || i, 'R1', 'GENERAL' FROM generate_series(3, $2::int) i
	`, eventID, n); err != nil {
		t.Fatal(err)
	}
}
