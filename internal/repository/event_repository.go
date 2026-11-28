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
	ErrEventNotFound = errors.New("event not found")
	ErrEventHasSales = errors.New("event has sold tickets")
)

type EventRepository struct{}

func NewEventRepository() *EventRepository {
	return &EventRepository{}
}

// Create inserts the event and its seats in one transaction, so an event never exists
// without seats. Seats are generated 10 per row (R1-S1..R1-S10, R2-S1, ...) in a single
// set-based INSERT. available_seats is stored for the schema but computed on every read.
func (r *EventRepository) Create(event *models.Event) error {
	tx, err := database.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	query := `
		INSERT INTO
		events (id, venue_id, title, description, event_date, ticket_price, total_seats, available_seats, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, created_at, updated_at
	`

	event.ID = uuid.New()
	now := time.Now()
	event.CreatedAt = now
	event.UpdatedAt = now
	event.AvailableSeats = event.TotalSeats

	err = tx.QueryRow(
		query,
		event.ID,
		event.VenueID,
		event.Title,
		event.Description,
		event.EventDate,
		event.TicketPrice,
		event.TotalSeats,
		event.AvailableSeats,
		event.CreatedBy,
		event.CreatedAt,
		event.UpdatedAt,
	).Scan(&event.ID, &event.CreatedAt, &event.UpdatedAt)
	if err != nil {
		return err
	}

	if _, err := tx.Exec(`
		INSERT INTO seats (event_id, seat_number, status)
		SELECT $1, 'R' || ((n - 1) / 10 + 1) || '-S' || ((n - 1) % 10 + 1), 'available'
		FROM generate_series(1, $2) AS n
	`, event.ID, event.TotalSeats); err != nil {
		return err
	}

	return tx.Commit()
}

func (r *EventRepository) FindByID(id uuid.UUID) (*models.Event, error) {
	query := `
		SELECT 
		id, venue_id, title, COALESCE(description, '') AS description, event_date, ticket_price, total_seats, (SELECT count(*) FROM seats s WHERE s.event_id = events.id AND s.status = 'available') AS available_seats, created_by, created_at, updated_at
		FROM events
		WHERE id = $1
	`

	event := &models.Event{}
	// Use read replica for read operations
	err := database.GetReadDB().QueryRow(query, id).Scan(
		&event.ID,
		&event.VenueID,
		&event.Title,
		&event.Description,
		&event.EventDate,
		&event.TicketPrice,
		&event.TotalSeats,
		&event.AvailableSeats,
		&event.CreatedBy,
		&event.CreatedAt,
		&event.UpdatedAt,
	)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrEventNotFound
		}
		return nil, err
	}

	return event, nil
}

func (r *EventRepository) ListAll() ([]*models.Event, error) {
	query := `
		SELECT id, venue_id, title, COALESCE(description, '') AS description, event_date, ticket_price, total_seats, (SELECT count(*) FROM seats s WHERE s.event_id = events.id AND s.status = 'available') AS available_seats, created_by, created_at, updated_at
		FROM events
		ORDER BY event_date ASC
	`
	rows, err := database.GetReadDB().Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []*models.Event
	for rows.Next() {
		event := &models.Event{}
		err := rows.Scan(
			&event.ID,
			&event.VenueID,
			&event.Title,
			&event.Description,
			&event.EventDate,
			&event.TicketPrice,
			&event.TotalSeats,
			&event.AvailableSeats,
			&event.CreatedBy,
			&event.CreatedAt,
			&event.UpdatedAt,
		)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}

	return events, rows.Err()
}

// Delete removes an event; its seats and bookings go with it (ON DELETE CASCADE).
// Unless force is set it refuses when tickets were sold, returning ErrEventHasSales
// and the number sold, because deleting would erase customers' purchases.
// shortcut: a purchase committing mid-delete is not re-checked; lock the event row if deletes get busy.
func (r *EventRepository) Delete(id uuid.UUID, force bool) (soldTickets int, err error) {
	res, err := database.DB.Exec(`
		DELETE FROM events e
		WHERE e.id = $1
		  AND ($2 OR NOT EXISTS (SELECT 1 FROM bookings b WHERE b.event_id = e.id AND b.status = 'purchased'))
	`, id, force)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return 0, nil
	}

	var exists bool
	err = database.DB.QueryRow(`
		SELECT EXISTS (SELECT 1 FROM events WHERE id = $1),
		       (SELECT count(*) FROM bookings WHERE event_id = $1 AND status = 'purchased')
	`, id).Scan(&exists, &soldTickets)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, ErrEventNotFound
	}
	return soldTickets, ErrEventHasSales
}
