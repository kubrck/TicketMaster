package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"

	"github.com/google/uuid"
)

var (
	ErrSeatNotFound      = errors.New("seat not found")
	ErrSeatNotAvailable  = errors.New("seat is not available")
	ErrSeatAlreadyBooked = errors.New("seat is currently being booked by another user")
)

type SeatRepository struct{}

func NewSeatRepository() *SeatRepository {
	return &SeatRepository{}
}

func (r *SeatRepository) FindByEventAndSeatNumber(eventID uuid.UUID, seatNumber string) (*models.Seat, error) {
	query := `
		SELECT 
		id, event_id, seat_number, row_number, section, status, reserved_at, reserved_until, created_at
		FROM seats
		WHERE event_id = $1 AND seat_number = $2
	`

	seat := &models.Seat{}
	var reservedAt, reservedUntil sql.NullTime
	var rowNumber, section sql.NullString

	err := database.DB.QueryRow(query, eventID, seatNumber).Scan(
		&seat.ID,
		&seat.EventID,
		&seat.SeatNumber,
		&rowNumber,
		&section,
		&seat.Status,
		&reservedAt,
		&reservedUntil,
		&seat.CreatedAt,
	)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrSeatNotFound
		}
		return nil, err
	}

	seat.RowNumber = rowNumber.String
	seat.Section = section.String
	if reservedAt.Valid {
		seat.ReservedAt = &reservedAt.Time
	}
	if reservedUntil.Valid {
		seat.ReservedUntil = &reservedUntil.Time
	}

	return seat, nil
}

// FindByEventID returns all seats for an event, optionally filtered by status.
// If status is empty, all seats are returned. Returns an empty slice if no seats found.
func (r *SeatRepository) FindByEventID(ctx context.Context, eventID uuid.UUID, status string) ([]*models.Seat, error) {
	var query string
	var args []interface{}

	if status != "" {
		query = `
			SELECT id, event_id, seat_number, row_number, section, status, reserved_at, reserved_until, created_at
			FROM seats
			WHERE event_id = $1 AND status = $2
			ORDER BY seat_number
		`
		args = []interface{}{eventID, status}
	} else {
		query = `
			SELECT id, event_id, seat_number, row_number, section, status, reserved_at, reserved_until, created_at
			FROM seats
			WHERE event_id = $1
			ORDER BY seat_number
		`
		args = []interface{}{eventID}
	}

	rows, err := database.DBForSeatRead(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query seats by event: %w", err)
	}
	defer rows.Close()

	seats := make([]*models.Seat, 0)
	for rows.Next() {
		seat := &models.Seat{}
		var reservedAt, reservedUntil sql.NullTime
		var rowNumber, section sql.NullString

		if err := rows.Scan(
			&seat.ID,
			&seat.EventID,
			&seat.SeatNumber,
			&rowNumber,
			&section,
			&seat.Status,
			&reservedAt,
			&reservedUntil,
			&seat.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan seat row: %w", err)
		}

		if rowNumber.Valid {
			seat.RowNumber = rowNumber.String
		}
		if section.Valid {
			seat.Section = section.String
		}
		if reservedAt.Valid {
			seat.ReservedAt = &reservedAt.Time
		}
		if reservedUntil.Valid {
			seat.ReservedUntil = &reservedUntil.Time
		}

		seats = append(seats, seat)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate seat rows: %w", err)
	}

	return seats, nil
}
