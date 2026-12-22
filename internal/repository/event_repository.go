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

// available_seats is counted, not read from the stale stored column.
const eventColumns = `id, venue_id, title, COALESCE(description, ''), event_date, ticket_price, total_seats,
	(SELECT count(*) FROM seats s WHERE s.event_id = events.id AND s.status = 'available'),
	waiting_room_size, created_by, created_at, updated_at`

func scanEvent(scan func(dest ...any) error) (*models.Event, error) {
	event := &models.Event{}
	err := scan(
		&event.ID,
		&event.VenueID,
		&event.Title,
		&event.Description,
		&event.EventDate,
		&event.TicketPrice,
		&event.TotalSeats,
		&event.AvailableSeats,
		&event.WaitingRoomSize,
		&event.CreatedBy,
		&event.CreatedAt,
		&event.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEventNotFound
	}
	if err != nil {
		return nil, err
	}
	return event, nil
}

func (r *EventRepository) FindByID(id uuid.UUID) (*models.Event, error) {
	// Use read replica for read operations
	return scanEvent(database.GetReadDB().QueryRow(`SELECT `+eventColumns+` FROM events WHERE id = $1`, id).Scan)
}

func (r *EventRepository) ListAll() ([]*models.Event, error) {
	rows, err := database.GetReadDB().Query(`SELECT ` + eventColumns + ` FROM events ORDER BY event_date ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := make([]*models.Event, 0) // [] in JSON, not null
	for rows.Next() {
		event, err := scanEvent(rows.Scan)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}

	return events, rows.Err()
}

// SetWaitingRoomSize returns the changed event as the primary has it: the replica may lag behind.
func (r *EventRepository) SetWaitingRoomSize(id uuid.UUID, size int) (*models.Event, error) {
	return scanEvent(database.DB.QueryRow(`UPDATE events SET waiting_room_size = $2 WHERE id = $1 RETURNING `+eventColumns, id, size).Scan)
}

// Delete removes an event; its seats and bookings go with it (ON DELETE CASCADE).
// Unless force is set it refuses when tickets were sold, returning ErrEventHasSales
// and the number sold, because deleting would erase customers' purchases.
func (r *EventRepository) Delete(id uuid.UUID, force bool) (soldTickets int, err error) {
	tx, err := database.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// The event lock stops new reservations; the booking locks wait for purchases already in
	// progress. The count is its own statement so that it sees what those purchases committed.
	var locked uuid.UUID
	if err := tx.QueryRow(`SELECT id FROM events WHERE id = $1 FOR UPDATE`, id).Scan(&locked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrEventNotFound
		}
		return 0, err
	}
	if _, err := tx.Exec(`SELECT 1 FROM bookings WHERE event_id = $1 ORDER BY id FOR UPDATE`, id); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(`SELECT count(*) FROM bookings WHERE event_id = $1 AND status = 'purchased'`, id).Scan(&soldTickets); err != nil {
		return 0, err
	}
	if soldTickets > 0 && !force {
		return soldTickets, ErrEventHasSales
	}
	if _, err := tx.Exec(`DELETE FROM events WHERE id = $1`, id); err != nil {
		return 0, err
	}
	return 0, tx.Commit()
}
