package models

import "time"

// WaitlistStatus is one user's view of an event's waitlist.
type WaitlistStatus struct {
	Position int            `json:"position"` // 1 = next; 0 = not in line
	Length   int            `json:"length"`
	Offer    *WaitlistOffer `json:"offer"` // the seat now held for this user, or null
}

// WaitlistOffer is a seat that came back and is held for this user until ExpiresAt.
type WaitlistOffer struct {
	SeatNumber string    `json:"seat_number"`
	ExpiresAt  time.Time `json:"expires_at"`
}
