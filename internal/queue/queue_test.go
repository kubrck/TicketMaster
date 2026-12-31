package queue

import (
	"encoding/json"
	"slices"
	"testing"

	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
)

// All the seats travel in one job, and a job queued by the previous version still names its seat.
func TestBookingJobSeats(t *testing.T) {
	event := uuid.New()
	sent, err := json.Marshal(BookingJob{ReserveSeatsRequest: models.ReserveSeatsRequest{EventID: event, SeatNumbers: []string{"R1-S1", "R1-S2"}}})
	if err != nil {
		t.Fatal(err)
	}
	for payload, want := range map[string][]string{
		string(sent): {"R1-S1", "R1-S2"},
		`{"event_id":"` + event.String() + `","seat_number":"R1-S1","attempt":1}`: {"R1-S1"},
	} {
		var job BookingJob
		if err := json.Unmarshal([]byte(payload), &job); err != nil || job.EventID != event || !slices.Equal(job.Seats(), want) {
			t.Errorf("%s: event %s seats %v (%v), want %v", payload, job.EventID, job.Seats(), err, want)
		}
	}
}
