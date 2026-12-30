package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Cache configuration constants.
const (
	eventCacheKeyPrefix = "event:"
	eventCacheTTL       = time.Hour

	// A crowd watching one event shares each load of its seat map. Nothing clears this copy when
	// a seat changes: it simply runs out, and clients get each change over the WebSocket anyway.
	seatMapCacheKeyPrefix = "seatmap:"
	seatMapCacheTTL       = time.Second
)

// Sentinel errors for event service operations.
var (
	ErrEventNotFound = repository.ErrEventNotFound
	ErrVenueNotFound = repository.ErrVenueNotFound
	ErrEventHasSales = repository.ErrEventHasSales
	ErrOverCapacity  = errors.New("more seats than the venue holds")
)

// EventService handles event-related business logic.
type EventService struct {
	eventRepo *repository.EventRepository
	venueRepo *repository.VenueRepository
	seatRepo  *repository.SeatRepository
	redis     *redis.Client
	config    *config.Config
}

// NewEventService creates a new EventService instance.
func NewEventService(
	eventRepo *repository.EventRepository,
	venueRepo *repository.VenueRepository,
	seatRepo *repository.SeatRepository,
	redisClient *redis.Client,
	cfg *config.Config,
) *EventService {
	return &EventService{
		eventRepo: eventRepo,
		venueRepo: venueRepo,
		seatRepo:  seatRepo,
		redis:     redisClient,
		config:    cfg,
	}
}

// CreateEvent creates a new event with the specified details and generates seats.
func (s *EventService) CreateEvent(ctx context.Context, req *models.CreateEventRequest, createdBy uuid.UUID) (*models.Event, error) {
	venue, err := s.venueRepo.FindByID(req.VenueID)
	if err != nil {
		if errors.Is(err, repository.ErrVenueNotFound) {
			return nil, ErrVenueNotFound
		}
		return nil, fmt.Errorf("find venue: %w", err)
	}
	if req.TotalSeats > venue.Capacity {
		return nil, fmt.Errorf("%w: %s holds %d", ErrOverCapacity, venue.Name, venue.Capacity)
	}

	event := &models.Event{
		VenueID:     req.VenueID,
		Title:       req.Title,
		Description: req.Description,
		EventDate:   req.EventDate,
		TicketPrice: req.TicketPrice,
		TotalSeats:  req.TotalSeats,
		CreatedBy:   createdBy,
	}

	if err := s.eventRepo.Create(event); err != nil {
		return nil, fmt.Errorf("create event: %w", err)
	}

	s.invalidateEventCache(ctx, event.ID)

	return event, nil
}

// GetEventByID retrieves an event by its UUID, using cache when available.
func (s *EventService) GetEventByID(ctx context.Context, id uuid.UUID) (*models.Event, error) {
	if cached, err := s.getEventFromCache(ctx, id); err == nil && cached != nil {
		return cached, nil
	}

	event, err := s.eventRepo.FindByID(id)
	if err != nil {
		if errors.Is(err, repository.ErrEventNotFound) {
			return nil, ErrEventNotFound
		}
		return nil, fmt.Errorf("find event: %w", err)
	}

	s.cacheEvent(ctx, event)

	return event, nil
}

// ListEvents retrieves all events.
func (s *EventService) ListEvents(ctx context.Context) ([]*models.Event, error) {
	events, err := s.eventRepo.ListAll()
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return events, nil
}

// DeleteEvent deletes an event with its seats and bookings. Without force it refuses
// when tickets were sold (ErrEventHasSales, with the count).
func (s *EventService) DeleteEvent(ctx context.Context, id uuid.UUID, force bool) (soldTickets int, err error) {
	sold, err := s.eventRepo.Delete(id, force)
	switch {
	case errors.Is(err, repository.ErrEventNotFound):
		return 0, ErrEventNotFound
	case errors.Is(err, repository.ErrEventHasSales):
		return sold, ErrEventHasSales
	case err != nil:
		return 0, fmt.Errorf("delete event: %w", err)
	}
	s.invalidateEventCache(ctx, id)
	return 0, nil
}

// SetWaitingRoomSize limits how many people can shop for an event at once; 0 lifts the limit.
func (s *EventService) SetWaitingRoomSize(ctx context.Context, id uuid.UUID, size int) (*models.Event, error) {
	event, err := s.eventRepo.SetWaitingRoomSize(id, size)
	if err != nil {
		return nil, fmt.Errorf("set waiting room size: %w", err)
	}
	s.cacheEvent(ctx, event) // not just cleared: a lagging replica could put the old size back
	return event, nil
}

// SeatsSummary contains aggregated counts of seats by status.
type SeatsSummary struct {
	Total     int `json:"total"`
	Available int `json:"available"`
	Reserved  int `json:"reserved"`
	Sold      int `json:"sold"`
}

// SeatsResponse contains the seats list and summary for an event.
type SeatsResponse struct {
	EventID uuid.UUID      `json:"event_id"`
	Summary SeatsSummary   `json:"summary"`
	Seats   []*models.Seat `json:"seats"`
}

// GetEventSeats returns all seats for an event with optional status filter.
// The summary always reflects totals across all seats regardless of filter.
func (s *EventService) GetEventSeats(ctx context.Context, eventID uuid.UUID, statusFilter string) (*SeatsResponse, error) {
	allSeats, err := s.loadSeatMap(ctx, eventID)
	if err != nil {
		return nil, err
	}

	summary := s.calculateSeatsSummary(allSeats)

	seats := allSeats
	if statusFilter != "" {
		seats = make([]*models.Seat, 0) // [] in JSON, not null
		for _, seat := range allSeats {
			if string(seat.Status) == statusFilter {
				seats = append(seats, seat)
			}
		}
	}

	return &SeatsResponse{
		EventID: eventID,
		Summary: summary,
		Seats:   seats,
	}, nil
}

// loadSeatMap returns every seat of an event, from a copy at most seatMapCacheTTL old if there is one.
// shortcut: requests arriving together just after the copy runs out each query the database, add
// singleflight if that shows up as load.
func (s *EventService) loadSeatMap(ctx context.Context, eventID uuid.UUID) ([]*models.Seat, error) {
	useCache := s.redis != nil && !database.UsePrimaryForSeatReads(ctx)
	key := seatMapCacheKeyPrefix + eventID.String()
	if useCache {
		if data, err := s.redis.Get(ctx, key).Bytes(); err == nil {
			var seats []*models.Seat
			if json.Unmarshal(data, &seats) == nil {
				return seats, nil
			}
		}
	}

	if _, err := s.eventRepo.FindByID(eventID); err != nil {
		if errors.Is(err, repository.ErrEventNotFound) {
			return nil, ErrEventNotFound
		}
		return nil, fmt.Errorf("find event: %w", err)
	}
	seats, err := s.seatRepo.FindByEventID(ctx, eventID)
	if err != nil {
		return nil, fmt.Errorf("find seats: %w", err)
	}

	if useCache {
		if data, err := json.Marshal(seats); err == nil {
			_ = s.redis.Set(ctx, key, data, seatMapCacheTTL).Err()
		}
	}
	return seats, nil
}

// calculateSeatsSummary aggregates seat counts by status.
func (s *EventService) calculateSeatsSummary(seats []*models.Seat) SeatsSummary {
	summary := SeatsSummary{Total: len(seats)}
	for _, seat := range seats {
		switch seat.Status {
		case models.SeatStatusAvailable:
			summary.Available++
		case models.SeatStatusReserved:
			summary.Reserved++
		case models.SeatStatusSold:
			summary.Sold++
		}
	}
	return summary
}

// InvalidateEventCache removes the cached event data for the given event ID.
// This is exposed for use by other services (e.g., BookingService) when seat
// availability changes.
func (s *EventService) InvalidateEventCache(ctx context.Context, eventID uuid.UUID) {
	s.invalidateEventCache(ctx, eventID)
}

func (s *EventService) getEventFromCache(ctx context.Context, id uuid.UUID) (*models.Event, error) {
	if s.redis == nil {
		return nil, errors.New("redis not available")
	}

	key := eventCacheKeyPrefix + id.String()
	data, err := s.redis.Get(ctx, key).Result()
	if err != nil {
		return nil, err
	}

	var event models.Event
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return nil, fmt.Errorf("unmarshal cached event: %w", err)
	}

	return &event, nil
}

func (s *EventService) cacheEvent(ctx context.Context, event *models.Event) {
	if s.redis == nil {
		return
	}

	key := eventCacheKeyPrefix + event.ID.String()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}

	_ = s.redis.Set(ctx, key, data, eventCacheTTL).Err()
}

func (s *EventService) invalidateEventCache(ctx context.Context, id uuid.UUID) {
	if s.redis == nil {
		return
	}

	key := eventCacheKeyPrefix + id.String()
	_ = s.redis.Del(ctx, key).Err()
}
