package services

import (
	"cmp"
	"fmt"
	"slices"

	"event-ticketing-system/internal/models"
)

// maxSeatOptions is how many places to sit are offered at once.
const maxSeatOptions = 3

// findSeatsTogether returns up to maxSeatOptions places where n people can sit side by side, best
// first, each from a different row. area is "front", "middle" or "back"; anything else means front.
func findSeatsTogether(seats []*models.Seat, n int, area string) [][]string {
	if n < 1 {
		return nil
	}
	rows := map[int][]int{} // row number → its free seats
	lastRow, widest := 0, 0
	for _, seat := range seats {
		var row, number int
		// Every event names its seats like R1-S3. Sorting the names would put S10 before S2.
		if _, err := fmt.Sscanf(seat.SeatNumber, "R%d-S%d", &row, &number); err != nil {
			continue
		}
		lastRow, widest = max(lastRow, row), max(widest, number)
		if seat.Status == models.SeatStatusAvailable {
			rows[row] = append(rows[row], number)
		}
	}

	type option struct{ row, first, rowRank, offCentre int }
	var best []option
	for row, free := range rows {
		slices.Sort(free)
		rank := row // distance from the area asked for
		switch area {
		case "middle":
			rank = abs(2*row - (lastRow + 1))
		case "back":
			rank = -row
		}
		found := option{rowRank: rank, offCentre: -1}
		for i := 0; i+n <= len(free); i++ {
			if free[i+n-1]-free[i] != n-1 {
				continue // someone else sits in between
			}
			off := abs(free[i] + free[i+n-1] - (widest + 1))
			if found.offCentre < 0 || off < found.offCentre {
				found.row, found.first, found.offCentre = row, free[i], off
			}
		}
		if found.offCentre >= 0 {
			best = append(best, found)
		}
	}
	slices.SortFunc(best, func(a, b option) int {
		return cmp.Or(a.rowRank-b.rowRank, a.offCentre-b.offCentre, a.row-b.row)
	})

	options := make([][]string, 0, maxSeatOptions)
	for _, o := range best[:min(len(best), maxSeatOptions)] {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("R%d-S%d", o.row, o.first+i)
		}
		options = append(options, names)
	}
	return options
}

func abs(n int) int {
	return max(n, -n)
}
