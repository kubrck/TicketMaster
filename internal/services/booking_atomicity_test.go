package services

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
)

func atomicityConfig(t *testing.T) *config.Config {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	cfg := &config.Config{
		Database: config.DatabaseConfig{URL: dsn},
		Booking:  config.BookingConfig{ReservationTimeoutMinutes: 10},
	}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() }) // or the tests together use up Postgres's connections
	return cfg
}

// TestBulkReserveAllOrNothing: one unavailable seat must leave no trace of the others, neither
// in the database nor on live seat maps.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run 'Bulk|Delete|OneActive' -v
func TestBulkReserveAllOrNothing(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	buyers, eventID := seedRaceEvent(t, database.DB, 2)
	svc := NewBookingService(repository.NewBookingRepository(), cfg, nil, NewPaymentService(cfg))

	taken, err := svc.ReserveSeat(ctx, buyers[1], &models.ReserveSeatRequest{EventID: eventID, SeatNumber: "R1-S2"})
	if err != nil {
		t.Fatalf("other buyer: %v", err)
	}
	pub := &recordingPublisher{}
	svc.SetEventPublisher(pub)
	bulk := func(seats ...string) ([]*models.Booking, error) {
		return svc.BulkReserve(ctx, buyers[0], &models.BulkReserveRequest{EventID: eventID, SeatNumbers: seats})
	}

	for seat, want := range map[string]error{"R1-S2": ErrSeatNotAvailable, "R9-S9": ErrSeatNotFound, "R1-S1": ErrSeatNotAvailable} {
		if _, err := bulk("R1-S1", seat); !errors.Is(err, want) {
			t.Errorf("R1-S1 + %s: got %v, want %v", seat, err, want)
		}
	}
	var rows int
	var status string
	mustScan(t, database.DB.QueryRow(`SELECT count(*) FROM bookings WHERE user_id = $1`, buyers[0]), &rows)
	mustScan(t, database.DB.QueryRow(`SELECT status FROM seats WHERE event_id = $1 AND seat_number = 'R1-S1'`, eventID), &status)
	if rows != 0 || status != "available" || len(pub.events) != 0 {
		t.Fatalf("after failures: bookings=%d R1-S1=%s events=%v, want 0, available, none", rows, status, pub.events)
	}

	if err := svc.CancelBooking(ctx, buyers[1], taken.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	pub.events = nil
	if got, err := bulk("R1-S1", "R1-S2"); err != nil || len(got) != 2 || len(pub.events) != 2 {
		t.Fatalf("both free: got %d bookings, events %v, err %v", len(got), pub.events, err)
	}
}

// TestOneActiveBookingPerSeat: the database refuses a second active booking by itself.
func TestOneActiveBookingPerSeat(t *testing.T) {
	atomicityConfig(t)
	buyers, eventID := seedRaceEvent(t, database.DB, 2)
	b, err := repository.NewBookingRepository().CreateReservation(buyers[0], eventID, "R1-S1", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := database.DB.Exec(`INSERT INTO bookings (user_id, event_id, seat_id, total_amount, expires_at) VALUES ($1, $2, $3, 10, now())`,
		buyers[1], eventID, b.SeatID); err == nil {
		t.Fatal("a second active booking for the same seat was accepted")
	}
}

// TestDeleteEventWaitsForPurchase: a purchase that commits while a delete is running must be
// seen by it, or the delete would erase a ticket that was just bought.
func TestDeleteEventWaitsForPurchase(t *testing.T) {
	atomicityConfig(t)
	buyers, eventID := seedRaceEvent(t, database.DB, 1)
	repo := repository.NewBookingRepository()
	b, err := repo.CreateReservation(buyers[0], eventID, "R1-S1", time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	purchase, err := database.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer purchase.Rollback()
	if _, err := purchase.Exec(`UPDATE bookings SET status = 'purchased' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() {
		_, err := repository.NewEventRepository().Delete(eventID, false)
		deleted <- err
	}()
	select {
	case err := <-deleted:
		t.Fatalf("delete did not wait for the open purchase: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := purchase.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; !errors.Is(err, repository.ErrEventHasSales) {
		t.Fatalf("delete: got %v, want ErrEventHasSales", err)
	}
	if _, err := repo.FindByID(b.ID); err != nil {
		t.Fatalf("the purchase must survive: %v", err)
	}
}

// TestGroupBoughtTogether: seats reserved together are paid once, for the full amount, and are
// purchased, cancelled or given back late only as a whole.
func TestGroupBoughtTogether(t *testing.T) {
	cfg := atomicityConfig(t)
	ctx := context.Background()
	buyers, eventID := seedRaceEvent(t, database.DB, 2)
	repo := repository.NewBookingRepository()
	gateway := &fakeGateway{status: PaymentPending}
	svc := NewBookingService(repo, cfg, nil, gateway)
	reserveBoth := func() []*models.Booking {
		t.Helper()
		group, err := svc.BulkReserve(ctx, buyers[0], &models.BulkReserveRequest{EventID: eventID, SeatNumbers: []string{"R1-S1", "R1-S2"}})
		if err != nil {
			t.Fatalf("reserve both: %v", err)
		}
		return group
	}
	statuses := func(group []*models.Booking) (got [2]models.BookingStatus) {
		t.Helper()
		for i, b := range group {
			found, err := repo.FindByID(b.ID)
			if err != nil {
				t.Fatal(err)
			}
			got[i] = found.Status
		}
		return got
	}
	both := func(s models.BookingStatus) [2]models.BookingStatus { return [2]models.BookingStatus{s, s} }

	// Cancelling either seat releases both.
	cancelled := reserveBoth()
	if err := svc.CancelBooking(ctx, buyers[0], cancelled[1].ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got := statuses(cancelled); got != both(models.BookingStatusCancelled) {
		t.Fatalf("after cancel: %v", got)
	}

	// Paying through different seats of the group reuses one payment for both prices.
	paid := reserveBoth()
	for _, b := range paid {
		if _, err := svc.StartPayment(ctx, buyers[0], b.ID); err != nil {
			t.Fatalf("start payment: %v", err)
		}
	}
	if len(gateway.prepared) != 1 || gateway.prepared[0] != 2000 {
		t.Fatalf("payments prepared: %v, want one of 2000", gateway.prepared)
	}

	// The hold runs out, someone else takes one of the seats, then the payment lands: neither
	// seat is given, and the whole payment goes back.
	if _, err := database.DB.Exec(`UPDATE bookings SET expires_at = now() - interval '1 day' WHERE group_id = $1`, paid[0].GroupID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReleaseExpiredBookingByID(ctx, paid[0].ID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := statuses(paid); got != both(models.BookingStatusExpired) {
		t.Fatalf("after expiry: %v", got)
	}
	other, err := repo.CreateReservation(buyers[1], eventID, "R1-S2", time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("other buyer: %v", err)
	}
	gateway.status = PaymentSucceeded
	if _, err := svc.PurchaseBooking(ctx, buyers[0], paid[0].ID); !errors.Is(err, ErrPaidAfterExpiry) || len(gateway.refunded) != 1 {
		t.Fatalf("one seat gone: err %v, refunds %v", err, gateway.refunded)
	}
	if got := statuses(paid); got != both(models.BookingStatusExpired) {
		t.Fatalf("one seat gone: %v, want both still expired", got)
	}

	// Both free again: a late payment gets both.
	if _, _, err := repo.CancelReservation(other.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PurchaseBooking(ctx, buyers[0], paid[1].ID); err != nil {
		t.Fatalf("late payment, seats free: %v", err)
	}
	if got := statuses(paid); got != both(models.BookingStatusPurchased) {
		t.Fatalf("after purchase: %v", got)
	}
}

func TestCreateEventRespectsVenueCapacity(t *testing.T) {
	cfg := atomicityConfig(t)
	buyers, eventID := seedRaceEvent(t, database.DB, 1) // its venue holds 2
	var venueID uuid.UUID
	mustScan(t, database.DB.QueryRow(`SELECT venue_id FROM events WHERE id = $1`, eventID), &venueID)
	svc := NewEventService(repository.NewEventRepository(), repository.NewVenueRepository(), repository.NewSeatRepository(), nil, cfg)
	for seats, want := range map[int]error{2: nil, 3: ErrOverCapacity} {
		req := &models.CreateEventRequest{VenueID: venueID, Title: "t", EventDate: time.Now().Add(time.Hour), TicketPrice: 10, TotalSeats: seats}
		if _, err := svc.CreateEvent(context.Background(), req, buyers[0]); !errors.Is(err, want) {
			t.Errorf("%d seats: got %v, want %v", seats, err, want)
		}
	}
}

type fakeStore struct {
	BookingStore // panics on any call the test doesn't expect
	booking      *models.Booking
	completeErr  error
}

func (f *fakeStore) FindByID(uuid.UUID) (*models.Booking, error) { return f.booking, nil }
func (f *fakeStore) CompletePaidPurchase(uuid.UUID) ([]*models.Booking, error) {
	return []*models.Booking{f.booking}, f.completeErr
}

type fakeGateway struct {
	PaymentGateway
	status   string
	prepared []int64 // amounts
	refunded []string
}

func (f *fakeGateway) IsEnabled() bool { return true }
func (f *fakeGateway) PreparePaymentIntent(_ context.Context, group []*models.Booking) (*PaymentResult, error) {
	var amount int64
	for _, b := range group {
		amount += toCents(b.TotalAmount)
	}
	f.prepared = append(f.prepared, amount)
	return &PaymentResult{PaymentID: "order_" + group[0].GroupID.String()}, nil
}
func (f *fakeGateway) GetPayment(context.Context, string) (*PaymentResult, error) {
	return &PaymentResult{Status: f.status}, nil
}
func (f *fakeGateway) RefundPayment(_ context.Context, orderID string) error {
	f.refunded = append(f.refunded, orderID)
	return nil
}

// TestPurchaseRefundsWhenSeatIsGone: money is returned exactly when it was taken and the seat
// can't be given. No database or Razorpay needed.
func TestPurchaseRefundsWhenSeatIsGone(t *testing.T) {
	userID, order, dbDown := uuid.New(), "order_1", errors.New("connection reset by peer")
	for name, c := range map[string]struct {
		payment     string
		completeErr error
		want        error
		refunds     int
	}{
		"paid, seat free":        {PaymentSucceeded, nil, nil, 0},
		"paid, seat gone":        {PaymentSucceeded, ErrSeatNotAvailable, ErrPaidAfterExpiry, 1},
		"paid, database down":    {PaymentSucceeded, dbDown, dbDown, 0},         // temporary: retried, not refunded
		"already refunded":       {PaymentRefunded, nil, ErrPaidAfterExpiry, 0}, // must not get the seat for free
		"not paid, seat is held": {PaymentPending, nil, ErrPaymentNotCompleted, 0},
	} {
		t.Run(name, func(t *testing.T) {
			booking := &models.Booking{ID: uuid.New(), UserID: userID, Status: models.BookingStatusExpired, PaymentIntentID: &order}
			gateway := &fakeGateway{status: c.payment}
			svc := NewBookingService(&fakeStore{booking: booking, completeErr: c.completeErr}, &config.Config{}, nil, gateway)
			if _, err := svc.PurchaseBooking(context.Background(), userID, booking.ID); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
			if len(gateway.refunded) != c.refunds {
				t.Errorf("refunds = %v, want %d", gateway.refunded, c.refunds)
			}
		})
	}
}
