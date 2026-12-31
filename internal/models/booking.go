package models

import (
	"time"

	"github.com/google/uuid"
)

type BookingStatus string

const (
	BookingStatusReserved  BookingStatus = "reserved"
	BookingStatusPurchased BookingStatus = "purchased"
	BookingStatusCancelled BookingStatus = "cancelled"
	BookingStatusExpired   BookingStatus = "expired"
)

type Booking struct {
	ID          uuid.UUID     `json:"id" db:"id"`
	GroupID     uuid.UUID     `json:"group_id" db:"group_id"` // shared by seats reserved together
	UserID      uuid.UUID     `json:"user_id" db:"user_id"`
	EventID     uuid.UUID     `json:"event_id" db:"event_id"`
	SeatID      uuid.UUID     `json:"seat_id" db:"seat_id"`
	Status      BookingStatus `json:"status" db:"status"`
	TotalAmount float64       `json:"total_amount" db:"total_amount"`
	ReservedAt  time.Time     `json:"reserved_at" db:"reserved_at"`
	PurchasedAt       *time.Time `json:"purchased_at,omitempty" db:"purchased_at"`
	PaymentIntentID   *string    `json:"payment_intent_id,omitempty" db:"payment_intent_id"`
	FromWaitlist      bool       `json:"from_waitlist" db:"from_waitlist"` // offered to this user, not picked
	ExpiresAt         time.Time  `json:"expires_at" db:"expires_at"`
	CreatedAt   time.Time     `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time     `json:"updated_at" db:"updated_at"`
}

type ReserveSeatsRequest struct {
	EventID     uuid.UUID `json:"event_id" binding:"required"`
	SeatNumbers []string  `json:"seat_numbers" binding:"required_without=SeatNumber,omitempty,min=1,max=10,dive,required"` // = repository.MaxTicketsPerUser
	// shortcut: the old one-seat format, for pages opened before the switch; remove once it is live.
	SeatNumber string `json:"seat_number" swaggerignore:"true"`
}

// Seats returns the requested seats, whichever format they came in.
func (r ReserveSeatsRequest) Seats() []string {
	if len(r.SeatNumbers) == 0 {
		return []string{r.SeatNumber}
	}
	return r.SeatNumbers
}

type PurchaseBookingRequest struct {
	BookingID      uuid.UUID `json:"booking_id" binding:"required"`
	IdempotencyKey string    `json:"idempotency_key"`
}

type BookingWithDetails struct {
	Booking
	EventTitle string    `json:"event_title"`
	EventDate  time.Time `json:"event_date"`
	SeatNumber string    `json:"seat_number"`
	VenueName  string    `json:"venue_name"`
}
