package models

import (
	"slices"
	"testing"

	"github.com/gin-gonic/gin/binding"
)

// One request carries every seat; the old one-seat format still works during the switch.
func TestReserveSeatsRequestFormats(t *testing.T) {
	const event = `{"event_id":"6f1c1a52-6a50-4f0c-9d0e-0a4a3a0f9b11"`
	for body, want := range map[string][]string{
		event + `,"seat_numbers":["R1-S1"]}`:         {"R1-S1"},
		event + `,"seat_numbers":["R1-S1","R1-S2"]}`: {"R1-S1", "R1-S2"},
		event + `,"seat_number":"R1-S1"}`:            {"R1-S1"}, // old format
		event + `}`:                                  nil,
		event + `,"seat_number":""}`:                 nil,
		event + `,"seat_numbers":[]}`:                nil,
		event + `,"seat_numbers":[""]}`:              nil,
		event + `,"seat_numbers":["1","2","3","4","5","6","7","8","9","10","11"]}`: nil,
		`{"seat_numbers":["R1-S1"]}`: nil,
	} {
		var req ReserveSeatsRequest
		err := binding.JSON.BindBody([]byte(body), &req)
		if (err != nil) != (want == nil) {
			t.Errorf("%s: error %v, want refused = %v", body, err, want == nil)
		} else if want != nil && !slices.Equal(req.Seats(), want) {
			t.Errorf("%s: seats %v, want %v", body, req.Seats(), want)
		}
	}
}
