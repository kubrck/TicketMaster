package repository

import (
	"database/sql"
	"errors"
	"time"

	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
)

var (
	ErrSeatsAvailable = errors.New("seats are available, so there is no waitlist; reserve one")
	ErrSoldOut        = errors.New("every seat has been paid for, so none can come back")
	ErrAlreadyHolding = errors.New("pay for or release the seats you are holding first")
)

// WaitlistRepository keeps each event's line of people waiting for a seat to come back. A row
// means "waiting": it is deleted when its owner is given a seat, which is then a normal booking.
//
// The line can only be non-empty while no seat is available, because joining and releasing
// seats both lock the event row first (lockEventTx) and so happen one at a time per event.
// Reserving doesn't take that lock, so it never waits for either.
type WaitlistRepository struct{}

func NewWaitlistRepository() *WaitlistRepository {
	return &WaitlistRepository{}
}

// Join adds the user to the end of the line. Joining twice keeps the first place.
func (r *WaitlistRepository) Join(userID, eventID uuid.UUID) error {
	tx, err := database.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := lockEventTx(tx, eventID); err != nil {
		return err
	}
	var available, held, holding bool
	var tickets int
	if err := tx.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM seats WHERE event_id = $1 AND status = 'available'),
		       EXISTS (SELECT 1 FROM seats WHERE event_id = $1 AND status = 'reserved'),
		       count(*) FILTER (WHERE status = 'reserved') > 0,
		       count(*)
		FROM bookings
		WHERE event_id = $1 AND user_id = $2 AND status IN ('reserved', 'purchased')
	`, eventID, userID).Scan(&available, &held, &holding, &tickets); err != nil {
		return err
	}
	switch {
	case available:
		return ErrSeatsAvailable
	case !held: // paid tickets can't be cancelled
		return ErrSoldOut
	case holding: // or letting a hold run out could hand the same seat back, again and again
		return ErrAlreadyHolding
	case tickets >= MaxTicketsPerUser:
		return ErrTicketLimitReached
	}
	if _, err := tx.Exec(`
		INSERT INTO waitlist_entries (event_id, user_id) VALUES ($1, $2)
		ON CONFLICT (event_id, user_id) DO NOTHING
	`, eventID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

// Leave removes the user from the line; it is not an error if they weren't in it.
func (r *WaitlistRepository) Leave(userID, eventID uuid.UUID) error {
	_, err := database.DB.Exec(`DELETE FROM waitlist_entries WHERE event_id = $1 AND user_id = $2`, eventID, userID)
	return err
}

// Status returns the user's place in line and the seat they were offered, if any. It reads the
// primary: a replica could still show the user waiting after their seat's 10 minutes began.
func (r *WaitlistRepository) Status(userID, eventID uuid.UUID) (*models.WaitlistStatus, error) {
	status := &models.WaitlistStatus{}
	var seat sql.NullString
	var expiresAt sql.NullTime
	err := database.DB.QueryRow(`
		SELECT (SELECT count(*) FROM waitlist_entries WHERE event_id = e.id),
		       (SELECT count(*) FROM waitlist_entries w
		        WHERE w.event_id = e.id AND w.place <= (SELECT place FROM waitlist_entries WHERE event_id = e.id AND user_id = $2)),
		       o.seat_number, o.expires_at
		FROM events e
		LEFT JOIN LATERAL (
			SELECT s.seat_number, b.expires_at
			FROM bookings b JOIN seats s ON s.id = b.seat_id
			WHERE b.event_id = e.id AND b.user_id = $2 AND b.status = 'reserved' AND b.from_waitlist
			LIMIT 1
		) o ON true
		WHERE e.id = $1
	`, eventID, userID).Scan(&status.Length, &status.Position, &seat, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventNotFound
	}
	if err != nil {
		return nil, err
	}
	if seat.Valid {
		status.Offer = &models.WaitlistOffer{SeatNumber: seat.String, ExpiresAt: expiresAt.Time}
	}
	return status, nil
}

// lockEventTx makes joins and releases of one event take turns, and returns its ticket price.
// NO KEY UPDATE doesn't conflict with the KEY SHARE lock that reservations take.
func lockEventTx(tx *sql.Tx, eventID uuid.UUID) (ticketPrice float64, err error) {
	err = tx.QueryRow(`SELECT ticket_price FROM events WHERE id = $1 FOR NO KEY UPDATE`, eventID).Scan(&ticketPrice)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrEventNotFound
	}
	return ticketPrice, err
}

// offerSeatsTx holds just-released seats for the people first in line, one seat each, until
// expiresAt. It must run in the transaction that released them, with the event locked.
func offerSeatsTx(tx *sql.Tx, eventID uuid.UUID, ticketPrice float64, released []*models.Booking, expiresAt time.Time) ([]*models.Booking, error) {
	var offers []*models.Booking
	for _, booking := range released {
		userID, err := nextInLineTx(tx, eventID)
		if errors.Is(err, sql.ErrNoRows) {
			break // nobody left waiting: the other seats stay available
		}
		if err != nil {
			return nil, err
		}
		var seatNumber string
		if err := tx.QueryRow(`SELECT seat_number FROM seats WHERE id = $1`, booking.SeatID).Scan(&seatNumber); err != nil {
			return nil, err
		}
		offer, err := holdSeatTx(tx, seatNumber, models.Booking{
			GroupID:      uuid.New(),
			UserID:       userID,
			EventID:      eventID,
			TotalAmount:  ticketPrice,
			ExpiresAt:    expiresAt,
			FromWaitlist: true,
		})
		if err != nil {
			return nil, err
		}
		offers = append(offers, offer)
	}
	return offers, nil
}

// nextInLineTx takes the first person out of the line, passing over anyone who has reached the
// ticket limit since they joined. sql.ErrNoRows means the line is empty.
func nextInLineTx(tx *sql.Tx, eventID uuid.UUID) (uuid.UUID, error) {
	for {
		var userID uuid.UUID
		if err := tx.QueryRow(`
			DELETE FROM waitlist_entries
			WHERE event_id = $1 AND place = (SELECT min(place) FROM waitlist_entries WHERE event_id = $1)
			RETURNING user_id
		`, eventID).Scan(&userID); err != nil {
			return uuid.Nil, err
		}
		held, err := lockAndCountTicketsTx(tx, userID, eventID)
		if err != nil {
			return uuid.Nil, err
		}
		if held < MaxTicketsPerUser {
			return userID, nil
		}
	}
}
