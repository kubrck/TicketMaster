package services

import (
	"errors"
	"fmt"
	"testing"

	"event-ticketing-system/internal/repository"
)

func TestIsPermanentBookingError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{ErrSeatNotAvailable, true},
		{fmt.Errorf("reserve: %w", ErrTicketLimit), true},
		{repository.ErrEventNotFound, true},
		{ErrBookingExpired, true},
		{ErrSeatBeingBooked, false},                     // lock contention: worth retrying
		{errors.New("connection reset by peer"), false}, // database hiccup: worth retrying
	}
	for _, c := range cases {
		if got := isPermanentBookingError(c.err); got != c.want {
			t.Errorf("isPermanentBookingError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
