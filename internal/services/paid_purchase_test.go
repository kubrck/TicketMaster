package services

import (
	"errors"
	"os"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"
)

func TestToCents(t *testing.T) {
	for amount, want := range map[float64]int64{19.99: 1999, 49.99: 4999, 0.29: 29, 10: 1000, 0.07: 7} {
		if got := toCents(amount); got != want {
			t.Errorf("toCents(%v) = %d, want %d", amount, got, want)
		}
	}
}

// TestCompletePaidPurchase covers a payment that succeeds around the end of a hold: the seat
// is kept while still held or free again, and refused (so the caller refunds) once someone
// else holds it. Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run Paid -v
func TestCompletePaidPurchase(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := database.Connect(&config.Config{Database: config.DatabaseConfig{URL: dsn}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	buyers, eventID := seedRaceEvent(t, database.DB, 2)
	if _, err := database.DB.Exec(`INSERT INTO seats (event_id, seat_number, row_number, section) VALUES ($1, 'R1-S3', 'R1', 'GENERAL')`, eventID); err != nil {
		t.Fatalf("seed seat: %v", err)
	}
	repo := repository.NewBookingRepository()

	reserveExpired := func(seat string, buyer int) *models.Booking {
		t.Helper()
		b, err := repo.CreateReservation(buyers[buyer], eventID, seat, time.Now().Add(10*time.Minute))
		if err != nil {
			t.Fatalf("reserve %s: %v", seat, err)
		}
		if _, err := database.DB.Exec(`UPDATE bookings SET expires_at = now() - interval '1 minute' WHERE id = $1`, b.ID); err != nil {
			t.Fatalf("expire: %v", err)
		}
		return b
	}
	seatStatus := func(seat string) string {
		t.Helper()
		var status string
		mustScan(t, database.DB.QueryRow(`SELECT status FROM seats WHERE event_id = $1 AND seat_number = $2`, eventID, seat), &status)
		return status
	}

	// Hold ran out but was not released yet: the seat is still this booking's.
	held := reserveExpired("R1-S1", 0)
	if b, err := repo.CompletePaidPurchase(held.ID); err != nil || b[0].Status != models.BookingStatusPurchased {
		t.Fatalf("expired but unreleased: got %v, %v", b, err)
	}
	if got := seatStatus("R1-S1"); got != string(models.SeatStatusSold) {
		t.Errorf("R1-S1 = %s, want sold", got)
	}
	if b, err := repo.CompletePaidPurchase(held.ID); err != nil || b[0].Status != models.BookingStatusPurchased {
		t.Errorf("repeat (retried webhook): got %v, %v", b, err)
	}

	// Released, and the seat is still free: it is taken back.
	released := reserveExpired("R1-S2", 0)
	if _, _, err := repo.ReleaseExpiredReservation(released.ID, time.Now()); err != nil {
		t.Fatalf("release: %v", err)
	}
	if b, err := repo.CompletePaidPurchase(released.ID); err != nil || b[0].Status != models.BookingStatusPurchased {
		t.Fatalf("released, seat free: got %v, %v", b, err)
	}

	// Released, and someone else holds the seat now: refused, and their hold is untouched.
	lost := reserveExpired("R1-S3", 0)
	if _, _, err := repo.ReleaseExpiredReservation(lost.ID, time.Now()); err != nil {
		t.Fatalf("release: %v", err)
	}
	other, err := repo.CreateReservation(buyers[1], eventID, "R1-S3", time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("other buyer reserve: %v", err)
	}
	if _, err := repo.CompletePaidPurchase(lost.ID); !errors.Is(err, repository.ErrSeatNotAvailable) {
		t.Fatalf("seat taken: got %v, want ErrSeatNotAvailable", err)
	}
	if b, _ := repo.FindByID(other.ID); b.Status != models.BookingStatusReserved {
		t.Errorf("other buyer's booking = %s, want reserved", b.Status)
	}
	if got := seatStatus("R1-S3"); got != string(models.SeatStatusReserved) {
		t.Errorf("R1-S3 = %s, want reserved", got)
	}
}
