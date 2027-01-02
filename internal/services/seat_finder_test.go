package services

import (
	"fmt"
	"reflect"
	"testing"

	"event-ticketing-system/internal/models"
)

// hall builds rows of 10 seats, all free except those in taken.
func hall(rows int, taken map[string]models.SeatStatus) []*models.Seat {
	var seats []*models.Seat
	for r := 1; r <= rows; r++ {
		for s := 1; s <= 10; s++ {
			seat := &models.Seat{SeatNumber: fmt.Sprintf("R%d-S%d", r, s), Status: models.SeatStatusAvailable}
			if status, ok := taken[seat.SeatNumber]; ok {
				seat.Status = status
			}
			seats = append(seats, seat)
		}
	}
	return seats
}

func take(names ...string) map[string]models.SeatStatus {
	taken := map[string]models.SeatStatus{}
	for i, name := range names {
		taken[name] = []models.SeatStatus{models.SeatStatusReserved, models.SeatStatusSold}[i%2]
	}
	return taken
}

func TestFindSeatsTogether(t *testing.T) {
	tests := []struct {
		name  string
		seats []*models.Seat
		n     int
		area  string
		want  [][]string
	}{
		{"front, in the middle of each row", hall(4, nil), 2, "front",
			[][]string{{"R1-S5", "R1-S6"}, {"R2-S5", "R2-S6"}, {"R3-S5", "R3-S6"}}},
		{"back row first", hall(4, nil), 2, "back",
			[][]string{{"R4-S5", "R4-S6"}, {"R3-S5", "R3-S6"}, {"R2-S5", "R2-S6"}}},
		{"middle rows first", hall(5, nil), 2, "middle",
			[][]string{{"R3-S5", "R3-S6"}, {"R2-S5", "R2-S6"}, {"R4-S5", "R4-S6"}}},
		{"row 10 comes after row 9", hall(10, nil), 10, "back",
			[][]string{names(10, 1, 10), names(9, 1, 10), names(8, 1, 10)}},
		// S10 sorts before S2 as text, which would make S1, S10, S2 look like neighbours
		{"S10 sits next to S9, not S1", hall(1, take("R1-S2", "R1-S3", "R1-S4", "R1-S5", "R1-S6", "R1-S7", "R1-S8")), 2, "front",
			[][]string{{"R1-S9", "R1-S10"}}},
		{"a held or sold seat splits the row", hall(1, take("R1-S3", "R1-S6", "R1-S9")), 3, "front", [][]string{}},
		{"seats never run on into the next row", hall(2, take("R1-S1", "R1-S2", "R1-S3", "R1-S4", "R1-S5", "R1-S6", "R1-S7", "R1-S8", "R2-S3")), 3, "front",
			[][]string{{"R2-S4", "R2-S5", "R2-S6"}}},
		{"more than a row holds", hall(2, nil), 11, "front", [][]string{}},
		{"no seats at all", nil, 1, "front", [][]string{}},
		{"zero people", hall(1, nil), 0, "front", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := findSeatsTogether(tt.seats, tt.n, tt.area); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func names(row, first, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("R%d-S%d", row, first+i)
	}
	return out
}
