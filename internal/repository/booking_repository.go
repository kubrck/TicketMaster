package repository

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
)

var (
	ErrBookingNotFound    = errors.New("booking not found")
	ErrNoAvailableSeats   = errors.New("no available seats")
	ErrBookingNotReserved = errors.New("this booking is no longer on hold")
	ErrBookingExpired     = errors.New("your hold ran out, so this booking can no longer be paid for")
	ErrEventOver          = errors.New("this event is over, so its seats can no longer be reserved")
	ErrTicketLimitReached = fmt.Errorf("ticket limit reached: at most %d tickets per event", MaxTicketsPerUser)
)

// MaxTicketsPerUser caps the seats one account can hold or buy for an event, so one account
// (or bot) can't reserve a whole show and keep re-holding it every time the holds expire.
const MaxTicketsPerUser = 10

type BookingRepository struct{}

const bookingSelectColumns = `
	id, group_id, user_id, event_id, seat_id, status, total_amount,
	reserved_at, purchased_at, expires_at, created_at, updated_at, payment_intent_id, from_waitlist`

func NewBookingRepository() *BookingRepository {
	return &BookingRepository{}
}

func applyBookingNullables(
	booking *models.Booking,
	purchasedAt sql.NullTime,
	paymentIntentID sql.NullString,
) {
	if purchasedAt.Valid {
		booking.PurchasedAt = &purchasedAt.Time
	}
	if paymentIntentID.Valid && paymentIntentID.String != "" {
		intentID := paymentIntentID.String
		booking.PaymentIntentID = &intentID
	}
}

// CreateReservation holds one seat for a user.
func (r *BookingRepository) CreateReservation(userID, eventID uuid.UUID, seatNumber string, expiresAt time.Time) (*models.Booking, error) {
	bookings, err := r.CreateReservations(userID, eventID, []string{seatNumber}, expiresAt)
	if err != nil {
		return nil, err
	}
	return bookings[0], nil
}

// CreateReservations holds every requested seat or none: one transaction, so a seat that can't
// be held rolls back the others before anyone else could see them as taken.
func (r *BookingRepository) CreateReservations(userID, eventID uuid.UUID, seatNumbers []string, expiresAt time.Time) ([]*models.Booking, error) {
	tx, err := database.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// KEY SHARE only conflicts with deleting the event (EventRepository.Delete), never with other
	// reservations. The booking insert's foreign key takes the same lock anyway; taking it first
	// keeps the lock order event -> seat, the same as a delete, so the two can't deadlock.
	var ticketPrice float64
	var eventDate time.Time
	err = tx.QueryRow(`SELECT ticket_price, event_date FROM events WHERE id = $1 FOR KEY SHARE`, eventID).Scan(&ticketPrice, &eventDate)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrEventNotFound
		}
		return nil, err
	}

	if eventDate.Before(time.Now()) {
		return nil, ErrEventOver
	}

	held, err := lockAndCountTicketsTx(tx, userID, eventID)
	if err != nil {
		return nil, err
	}
	if held+len(seatNumbers) > MaxTicketsPerUser {
		return nil, ErrTicketLimitReached
	}

	groupID := uuid.New()
	bookings := make([]*models.Booking, 0, len(seatNumbers))
	for _, seatNumber := range seatNumbers {
		booking, err := holdSeatTx(tx, seatNumber, models.Booking{
			GroupID:     groupID,
			UserID:      userID,
			EventID:     eventID,
			TotalAmount: ticketPrice,
			ExpiresAt:   expiresAt,
		})
		if err != nil {
			return nil, err
		}
		bookings = append(bookings, booking)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return bookings, nil
}

// lockAndCountTicketsTx returns how many seats a buyer holds or owns for an event. The lock makes
// one buyer's parallel requests count one at a time, so they can't all see "9 held" and overshoot
// the limit. It is per buyer and event, not the user's row: two events giving seats to the same
// waiting people in a different order would deadlock on the rows.
func lockAndCountTicketsTx(tx *sql.Tx, userID, eventID uuid.UUID) (held int, err error) {
	// The count must be its own statement: a statement's snapshot is taken when it starts, so a
	// count in the locking statement would miss the booking committed while it waited.
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, userID.String()+eventID.String()); err != nil {
		return 0, err
	}
	err = tx.QueryRow(`
		SELECT count(*) FROM bookings
		WHERE user_id = $1 AND event_id = $2 AND status IN ('reserved', 'purchased')
	`, userID, eventID).Scan(&held)
	return held, err
}

// holdSeatTx reserves one available seat and inserts booking for it, filling in the rest.
func holdSeatTx(tx *sql.Tx, seatNumber string, booking models.Booking) (*models.Booking, error) {
	seat, err := reserveSeatTx(tx, booking.EventID, seatNumber, booking.ExpiresAt)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	booking.ID = uuid.New()
	booking.SeatID = seat.ID
	booking.Status = models.BookingStatusReserved
	booking.ReservedAt, booking.CreatedAt, booking.UpdatedAt = now, now, now
	err = tx.QueryRow(`
		INSERT INTO bookings (id, group_id, user_id, event_id, seat_id, status, total_amount, reserved_at, expires_at, created_at, updated_at, from_waitlist)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, created_at, updated_at
	`,
		booking.ID,
		booking.GroupID,
		booking.UserID,
		booking.EventID,
		booking.SeatID,
		booking.Status,
		booking.TotalAmount,
		booking.ReservedAt,
		booking.ExpiresAt,
		booking.CreatedAt,
		booking.UpdatedAt,
		booking.FromWaitlist,
	).Scan(&booking.ID, &booking.CreatedAt, &booking.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &booking, nil
}

func (r *BookingRepository) FindByID(id uuid.UUID) (*models.Booking, error) {
	query := `
		SELECT ` + bookingSelectColumns + `
		FROM bookings
		WHERE id = $1
	`

	booking := &models.Booking{}
	var purchasedAt sql.NullTime
	var paymentIntentID sql.NullString

	err := database.DB.QueryRow(query, id).Scan(
		&booking.ID,
		&booking.GroupID,
		&booking.UserID,
		&booking.EventID,
		&booking.SeatID,
		&booking.Status,
		&booking.TotalAmount,
		&booking.ReservedAt,
		&purchasedAt,
		&booking.ExpiresAt,
		&booking.CreatedAt,
		&booking.UpdatedAt,
		&paymentIntentID,
		&booking.FromWaitlist,
	)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrBookingNotFound
		}
		return nil, err
	}

	applyBookingNullables(booking, purchasedAt, paymentIntentID)

	return booking, nil
}

// SetPaymentIntentID stores the payment reference (the Razorpay order ID) of the booking's group once.
func (r *BookingRepository) SetPaymentIntentID(id uuid.UUID, paymentIntentID string) (*models.Booking, error) {
	result, err := database.DB.Exec(`
		UPDATE bookings
		SET payment_intent_id = $1, updated_at = CURRENT_TIMESTAMP
		WHERE group_id = (SELECT group_id FROM bookings WHERE id = $2)
		  AND status IN ($3, $4)
		  AND (payment_intent_id IS NULL OR payment_intent_id = '')
	`, paymentIntentID, id, models.BookingStatusReserved, models.BookingStatusPurchased)
	if err != nil {
		return nil, err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if rowsAffected == 0 {
		existing, findErr := r.FindByID(id)
		if findErr != nil {
			return nil, findErr
		}
		if existing.PaymentIntentID != nil && *existing.PaymentIntentID != "" {
			return existing, nil
		}
		return nil, ErrBookingNotReserved
	}

	return r.FindByID(id)
}

func (r *BookingRepository) FindByUserID(userID uuid.UUID) ([]*models.BookingWithDetails, error) {
	query := `
		SELECT 
			b.id, b.group_id, b.user_id, b.event_id, b.seat_id, b.status, b.total_amount, 
			b.reserved_at, b.purchased_at, b.expires_at, b.created_at, b.updated_at, b.payment_intent_id, b.from_waitlist,
			e.title as event_title, e.event_date,
			s.seat_number, v.name as venue_name
		FROM bookings b
		JOIN events e ON b.event_id = e.id
		JOIN seats s ON b.seat_id = s.id
		JOIN venues v ON e.venue_id = v.id
		WHERE b.user_id = $1
		ORDER BY b.created_at DESC
	`
	// From the primary: a hold made a moment ago must be there, and the replica can lag.
	rows, err := database.DB.Query(query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	bookings := make([]*models.BookingWithDetails, 0) // [] in JSON, not null
	for rows.Next() {
		booking := &models.BookingWithDetails{}
		var purchasedAt sql.NullTime
		var paymentIntentID sql.NullString

		err := rows.Scan(
			&booking.ID,
			&booking.GroupID,
			&booking.UserID,
			&booking.EventID,
			&booking.SeatID,
			&booking.Status,
			&booking.TotalAmount,
			&booking.ReservedAt,
			&purchasedAt,
			&booking.ExpiresAt,
			&booking.CreatedAt,
			&booking.UpdatedAt,
			&paymentIntentID,
			&booking.FromWaitlist,
			&booking.EventTitle,
			&booking.EventDate,
			&booking.SeatNumber,
			&booking.VenueName,
		)
		if err != nil {
			return nil, err
		}

		applyBookingNullables(&booking.Booking, purchasedAt, paymentIntentID)

		bookings = append(bookings, booking)
	}

	return bookings, rows.Err()
}

// The methods below act on the whole group a booking belongs to and return all of it: every
// booking in a group always has the same status, expiry and payment.

// CompletePurchase marks a held group as bought. Repeating it changes nothing.
func (r *BookingRepository) CompletePurchase(id uuid.UUID) ([]*models.Booking, error) {
	return updateGroup(id, func(tx *sql.Tx, group []*models.Booking) error {
		switch {
		case group[0].Status == models.BookingStatusPurchased:
			return nil
		case group[0].Status != models.BookingStatusReserved:
			return ErrBookingNotReserved
		case time.Now().After(group[0].ExpiresAt):
			return ErrBookingExpired
		}
		return setGroupStatusTx(tx, group, models.BookingStatusPurchased, models.SeatStatusReserved, models.SeatStatusSold)
	})
}

// CompletePaidPurchase records a purchase whose payment has already succeeded. Unlike
// CompletePurchase it ignores the hold's expiry: money has been taken, so a group that still
// holds its seats keeps them, and a released one gets them back if all of them are still free.
// ErrSeatNotAvailable means a seat is gone and the payment must be refunded.
func (r *BookingRepository) CompletePaidPurchase(id uuid.UUID) ([]*models.Booking, error) {
	return updateGroup(id, func(tx *sql.Tx, group []*models.Booking) error {
		seatsWere := models.SeatStatusReserved
		switch group[0].Status {
		case models.BookingStatusPurchased:
			return nil
		case models.BookingStatusExpired, models.BookingStatusCancelled:
			seatsWere = models.SeatStatusAvailable
		}
		return setGroupStatusTx(tx, group, models.BookingStatusPurchased, seatsWere, models.SeatStatusSold)
	})
}

// ExtendReservation keeps a held group until extendUntil, or longer if it already lasts longer.
func (r *BookingRepository) ExtendReservation(id uuid.UUID, extendUntil time.Time) ([]*models.Booking, error) {
	return updateGroup(id, func(tx *sql.Tx, group []*models.Booking) error {
		if group[0].Status != models.BookingStatusReserved {
			return ErrBookingNotReserved
		}
		if time.Now().After(group[0].ExpiresAt) {
			return ErrBookingExpired
		}
		if !extendUntil.After(group[0].ExpiresAt) {
			return nil
		}
		if _, err := tx.Exec(`UPDATE bookings SET expires_at = $1 WHERE group_id = $2`, extendUntil, group[0].GroupID); err != nil {
			return err
		}
		for _, booking := range group {
			booking.ExpiresAt = extendUntil
		}
		_, err := tx.Exec(`
			UPDATE seats SET reserved_until = $1
			WHERE id IN (SELECT seat_id FROM bookings WHERE group_id = $2)
		`, extendUntil, group[0].GroupID)
		return err
	})
}

// ReleaseExpiredReservation frees a held group's seats once its time is up, and holds them until
// offerUntil for the first people on the waitlist, if there are any. It returns those offers too.
func (r *BookingRepository) ReleaseExpiredReservation(id uuid.UUID, offerUntil time.Time) (released, offers []*models.Booking, err error) {
	return releaseGroup(id, models.BookingStatusExpired, offerUntil)
}

// CancelReservation does the same as ReleaseExpiredReservation at the buyer's request.
func (r *BookingRepository) CancelReservation(id uuid.UUID, offerUntil time.Time) (released, offers []*models.Booking, err error) {
	return releaseGroup(id, models.BookingStatusCancelled, offerUntil)
}

func releaseGroup(id uuid.UUID, status models.BookingStatus, offerUntil time.Time) (released, offers []*models.Booking, err error) {
	booking, err := NewBookingRepository().FindByID(id)
	if err != nil {
		return nil, nil, err
	}
	tx, err := database.DB.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	// The event first, then its bookings: the same order as deleting an event.
	ticketPrice, err := lockEventTx(tx, booking.EventID)
	if err != nil {
		return nil, nil, err
	}
	group, err := lockGroupTx(tx, id)
	if err != nil {
		return nil, nil, err
	}
	if group[0].Status != models.BookingStatusReserved {
		return nil, nil, ErrBookingNotReserved
	}
	if status == models.BookingStatusExpired && time.Now().Before(group[0].ExpiresAt) {
		return nil, nil, ErrBookingNotReserved // extended meanwhile
	}
	if err := setGroupStatusTx(tx, group, status, models.SeatStatusReserved, models.SeatStatusAvailable); err != nil {
		return nil, nil, err
	}
	if offers, err = offerSeatsTx(tx, booking.EventID, ticketPrice, group, offerUntil); err != nil {
		return nil, nil, err
	}
	return group, offers, tx.Commit()
}

// updateGroup locks a booking's whole group and runs change on it in one transaction.
func updateGroup(id uuid.UUID, change func(*sql.Tx, []*models.Booking) error) ([]*models.Booking, error) {
	tx, err := database.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	group, err := lockGroupTx(tx, id)
	if err != nil {
		return nil, err
	}
	if err := change(tx, group); err != nil {
		return nil, err
	}
	return group, tx.Commit()
}

// lockGroupTx locks every booking of a group, ordered so that two transactions locking the same
// bookings can't deadlock.
func lockGroupTx(tx *sql.Tx, id uuid.UUID) ([]*models.Booking, error) {
	rows, err := tx.Query(`
		SELECT `+bookingSelectColumns+`
		FROM bookings
		WHERE group_id = (SELECT group_id FROM bookings WHERE id = $1)
		ORDER BY id
		FOR UPDATE
	`, id)
	if err != nil {
		return nil, err
	}
	group, err := scanBookings(rows)
	if err != nil {
		return nil, err
	}
	if len(group) == 0 {
		return nil, ErrBookingNotFound
	}
	return group, nil
}

// setGroupStatusTx moves a locked group to status and its seats from one status to another.
// If any seat isn't in the from status it changes nothing and returns ErrSeatNotAvailable.
func setGroupStatusTx(tx *sql.Tx, group []*models.Booking, status models.BookingStatus, from, to models.SeatStatus) error {
	result, err := tx.Exec(`
		UPDATE seats
		SET status = $1, reserved_at = NULL, reserved_until = NULL
		WHERE id IN (SELECT seat_id FROM bookings WHERE group_id = $2) AND status = $3
	`, to, group[0].GroupID, from)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != int64(len(group)) {
		return ErrSeatNotAvailable
	}

	var purchasedAt sql.NullTime
	var updatedAt time.Time
	if err := tx.QueryRow(`
		UPDATE bookings
		SET status = $1, updated_at = CURRENT_TIMESTAMP,
		    purchased_at = CASE WHEN $3 THEN CURRENT_TIMESTAMP ELSE purchased_at END
		WHERE group_id = $2
		RETURNING purchased_at, updated_at
	`, status, group[0].GroupID, status == models.BookingStatusPurchased).Scan(&purchasedAt, &updatedAt); err != nil {
		return err
	}
	for _, booking := range group {
		booking.Status = status
		booking.UpdatedAt = updatedAt
		applyBookingNullables(booking, purchasedAt, sql.NullString{})
	}
	return nil
}

func (r *BookingRepository) FindExpiredReservations() ([]*models.Booking, error) {
	query := `
		SELECT ` + bookingSelectColumns + `
		FROM bookings
		WHERE status = $1 AND expires_at < CURRENT_TIMESTAMP
	`

	rows, err := database.DB.Query(query, models.BookingStatusReserved)
	if err != nil {
		return nil, err
	}
	return scanBookings(rows)
}

func scanBookings(rows *sql.Rows) ([]*models.Booking, error) {
	defer rows.Close()

	var bookings []*models.Booking
	for rows.Next() {
		booking := &models.Booking{}
		var purchasedAt sql.NullTime
		var paymentIntentID sql.NullString

		err := rows.Scan(
			&booking.ID,
			&booking.GroupID,
			&booking.UserID,
			&booking.EventID,
			&booking.SeatID,
			&booking.Status,
			&booking.TotalAmount,
			&booking.ReservedAt,
			&purchasedAt,
			&booking.ExpiresAt,
			&booking.CreatedAt,
			&booking.UpdatedAt,
			&paymentIntentID,
			&booking.FromWaitlist,
		)
		if err != nil {
			return nil, err
		}

		applyBookingNullables(booking, purchasedAt, paymentIntentID)

		bookings = append(bookings, booking)
	}

	return bookings, rows.Err()
}

func reserveSeatTx(tx *sql.Tx, eventID uuid.UUID, seatNumber string, reservedUntil time.Time) (*models.Seat, error) {
	seat := &models.Seat{}
	var reservedAt, reservedUntilDB sql.NullTime
	var rowNumber, section sql.NullString

	err := tx.QueryRow(`
		SELECT id, event_id, seat_number, row_number, section, status, reserved_at, reserved_until, created_at
		FROM seats
		WHERE event_id = $1 AND seat_number = $2
		FOR UPDATE NOWAIT
	`, eventID, seatNumber).Scan(
		&seat.ID,
		&seat.EventID,
		&seat.SeatNumber,
		&rowNumber,
		&section,
		&seat.Status,
		&reservedAt,
		&reservedUntilDB,
		&seat.CreatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrSeatNotFound
		}
		if isLockNotAvailable(err) {
			return nil, ErrSeatAlreadyBooked
		}
		return nil, err
	}

	seat.RowNumber = rowNumber.String
	seat.Section = section.String
	if reservedAt.Valid {
		seat.ReservedAt = &reservedAt.Time
	}
	if reservedUntilDB.Valid {
		seat.ReservedUntil = &reservedUntilDB.Time
	}
	if seat.Status != models.SeatStatusAvailable {
		return nil, ErrSeatNotAvailable
	}
	if seat.ReservedUntil != nil && time.Now().Before(*seat.ReservedUntil) {
		return nil, ErrSeatNotAvailable
	}

	if _, err := tx.Exec(`
		UPDATE seats
		SET status = $1, reserved_at = CURRENT_TIMESTAMP, reserved_until = $2
		WHERE id = $3
	`, models.SeatStatusReserved, reservedUntil, seat.ID); err != nil {
		return nil, err
	}

	now := time.Now()
	seat.Status = models.SeatStatusReserved
	seat.ReservedAt = &now
	seat.ReservedUntil = &reservedUntil

	return seat, nil
}
