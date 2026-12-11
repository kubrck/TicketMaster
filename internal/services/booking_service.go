package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
)

// Configuration constants.
const (
	maxBulkSeats                = repository.MaxTicketsPerUser
	bulkChunkSize               = 50
	purchaseProcessingExtension = 2 * time.Minute
	paymentEntryExtension       = 5 * time.Minute // time to type card details
)

// Sentinel errors for booking service operations.
var (
	ErrBookingNotFound    = errors.New("booking not found")
	ErrNoAvailableSeats   = errors.New("no available seats")
	ErrSeatBeingBooked    = errors.New("seat is currently being booked by another user")
	ErrSeatNotAvailable   = errors.New("seat is not available")
	ErrUnauthorized       = errors.New("unauthorized")
	ErrNotReserved        = errors.New("booking is not in reserved status")
	ErrBookingExpired     = errors.New("booking has expired")
	ErrOnlyReservedCancel = errors.New("only reserved bookings can be cancelled")
	ErrNoSeatsRequested   = errors.New("no seats requested")
	ErrTooManySeats       = fmt.Errorf("maximum %d seats per bulk request", maxBulkSeats)
	ErrTicketLimit        = repository.ErrTicketLimitReached
)

// CacheInvalidator is a callback function type for invalidating event cache.
type CacheInvalidator func(ctx context.Context, eventID uuid.UUID)

type BookingEventPublisher interface {
	PublishBookingEvent(ctx context.Context, eventType string, booking *models.Booking, metadata map[string]interface{}) error
}

// BookingService handles booking-related business logic.
type BookingService struct {
	bookingRepo      *repository.BookingRepository
	eventRepo        *repository.EventRepository
	seatRepo         *repository.SeatRepository
	config           *config.Config
	expiryQueue      *queue.ExpiryQueue
	cacheInvalidator CacheInvalidator
	paymentService   *PaymentService
	eventPublisher   BookingEventPublisher
}

// NewBookingService creates a new BookingService instance.
func NewBookingService(
	bookingRepo *repository.BookingRepository,
	eventRepo *repository.EventRepository,
	seatRepo *repository.SeatRepository,
	cfg *config.Config,
	expiryQueue *queue.ExpiryQueue,
	paymentService *PaymentService,
) *BookingService {
	return &BookingService{
		bookingRepo:    bookingRepo,
		eventRepo:      eventRepo,
		seatRepo:       seatRepo,
		config:         cfg,
		expiryQueue:    expiryQueue,
		paymentService: paymentService,
	}
}

// SetCacheInvalidator sets the function to call when event cache needs invalidation.
func (s *BookingService) SetCacheInvalidator(invalidator CacheInvalidator) {
	s.cacheInvalidator = invalidator
}

func (s *BookingService) SetEventPublisher(publisher BookingEventPublisher) {
	s.eventPublisher = publisher
}

func (s *BookingService) invalidateCache(ctx context.Context, eventID uuid.UUID) {
	if s.cacheInvalidator != nil {
		s.cacheInvalidator(ctx, eventID)
	}
}

// ReserveSeat reserves a specific seat for a user with a time-limited hold.
func (s *BookingService) ReserveSeat(ctx context.Context, userID uuid.UUID, req *models.ReserveSeatRequest) (*models.Booking, error) {
	expiresAt := time.Now().Add(s.config.Booking.ReservationTimeout())
	booking, err := s.bookingRepo.CreateReservation(userID, req.EventID, req.SeatNumber, expiresAt)
	if err != nil {
		if errors.Is(err, repository.ErrSeatAlreadyBooked) {
			return nil, ErrSeatBeingBooked
		}
		if errors.Is(err, repository.ErrSeatNotAvailable) {
			return nil, ErrSeatNotAvailable
		}
		if errors.Is(err, repository.ErrNoAvailableSeats) {
			return nil, ErrNoAvailableSeats
		}
		if errors.Is(err, repository.ErrEventNotFound) {
			return nil, repository.ErrEventNotFound
		}
		if errors.Is(err, repository.ErrTicketLimitReached) {
			return nil, ErrTicketLimit
		}
		return nil, fmt.Errorf("create reservation: %w", err)
	}

	if s.expiryQueue != nil {
		if err := s.expiryQueue.Add(ctx, booking.ID.String(), booking.ExpiresAt); err != nil {
			log.Printf("Warning: failed to enqueue reservation expiry booking_id=%s: %v", booking.ID, err)
		}
	}

	s.markSeatReadPrimary(ctx, userID, req.EventID)
	s.invalidateCache(ctx, req.EventID)
	s.publishEvent(ctx, "booking.reserved", booking, map[string]interface{}{"source": "booking_service"})

	return booking, nil
}

// StartPayment returns the Razorpay order the browser's checkout pays, and extends the hold
// so the seat can't lapse while the customer is paying.
func (s *BookingService) StartPayment(ctx context.Context, userID, bookingID uuid.UUID) (*PaymentResult, error) {
	booking, err := s.findOwnBooking(userID, bookingID)
	if err != nil {
		return nil, err
	}
	if booking.Status != models.BookingStatusReserved {
		return nil, ErrNotReserved
	}
	if booking, err = s.extendHold(ctx, booking, paymentEntryExtension); err != nil {
		return nil, err
	}
	if booking, err = s.ensurePaymentIntent(ctx, booking); err != nil {
		return nil, err
	}
	return s.paymentService.GetPayment(ctx, *booking.PaymentIntentID)
}

// PurchaseBooking completes the purchase of a reserved booking. With Razorpay it records a
// payment the browser already made (called by the client after paying, and by the webhook,
// so it must be idempotent); without Razorpay keys the payment is simulated.
func (s *BookingService) PurchaseBooking(ctx context.Context, userID, bookingID uuid.UUID) (*models.Booking, error) {
	booking, err := s.findOwnBooking(userID, bookingID)
	if err != nil {
		return nil, err
	}
	if s.paymentService.IsEnabled() {
		return s.completePaidBooking(ctx, booking)
	}

	if booking.Status != models.BookingStatusReserved {
		return nil, ErrNotReserved
	}
	if time.Now().After(booking.ExpiresAt) {
		_ = s.ReleaseExpiredBooking(ctx, booking)
		return nil, ErrBookingExpired
	}
	if booking, err = s.extendHold(ctx, booking, purchaseProcessingExtension); err != nil {
		return nil, err
	}
	if booking, err = s.ensurePaymentIntent(ctx, booking); err != nil {
		return nil, err
	}

	booking, err = s.bookingRepo.CompletePurchase(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingExpired) {
			return nil, ErrBookingExpired
		}
		if errors.Is(err, repository.ErrBookingNotReserved) {
			if updated, findErr := s.bookingRepo.FindByID(bookingID); findErr == nil && updated.Status == models.BookingStatusPurchased {
				return updated, nil
			}
			return nil, ErrNotReserved
		}
		return nil, fmt.Errorf("complete purchase: %w", err)
	}
	s.afterPurchase(ctx, booking)
	return booking, nil
}

// completePaidBooking records the sale once Razorpay reports the order paid. A hold that
// ran out still gets its seat if nobody took it; otherwise the payment is refunded.
func (s *BookingService) completePaidBooking(ctx context.Context, booking *models.Booking) (*models.Booking, error) {
	if booking.Status == models.BookingStatusPurchased {
		return booking, nil
	}
	if booking.PaymentIntentID == nil || strings.TrimSpace(*booking.PaymentIntentID) == "" {
		if booking.Status != models.BookingStatusReserved {
			return nil, ErrNotReserved
		}
		return nil, ErrPaymentIntentMissing
	}
	payment, err := s.paymentService.GetPayment(ctx, *booking.PaymentIntentID)
	if err != nil {
		return nil, err
	}
	if payment.Status != PaymentSucceeded {
		return nil, ErrPaymentNotCompleted
	}

	purchased, err := s.bookingRepo.CompletePaidPurchase(booking.ID)
	if errors.Is(err, repository.ErrSeatNotAvailable) {
		if err := s.paymentService.RefundPayment(ctx, *booking.PaymentIntentID); err != nil {
			return nil, err // temporary: the caller retries, and the refund is idempotent
		}
		log.Printf("Refunded payment made after the hold expired booking_id=%s order=%s", booking.ID, *booking.PaymentIntentID)
		return nil, ErrPaidAfterExpiry
	}
	if err != nil {
		return nil, fmt.Errorf("complete paid purchase: %w", err)
	}
	s.afterPurchase(ctx, purchased)
	return purchased, nil
}

func (s *BookingService) afterPurchase(ctx context.Context, booking *models.Booking) {
	if s.expiryQueue != nil {
		if err := s.expiryQueue.Remove(ctx, booking.ID.String()); err != nil {
			log.Printf("Warning: failed to remove reservation expiry booking_id=%s: %v", booking.ID, err)
		}
	}
	s.markSeatReadPrimary(ctx, booking.UserID, booking.EventID)
	s.invalidateCache(ctx, booking.EventID)
	s.publishEvent(ctx, "booking.purchased", booking, map[string]interface{}{"source": "booking_service"})
}

func (s *BookingService) findOwnBooking(userID, bookingID uuid.UUID) (*models.Booking, error) {
	booking, err := s.bookingRepo.FindByID(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotFound) {
			return nil, ErrBookingNotFound
		}
		return nil, fmt.Errorf("find booking: %w", err)
	}
	if booking.UserID != userID {
		return nil, ErrUnauthorized
	}
	return booking, nil
}

// extendHold keeps a reservation alive for at least d more (never shortens it).
func (s *BookingService) extendHold(ctx context.Context, booking *models.Booking, d time.Duration) (*models.Booking, error) {
	if time.Now().After(booking.ExpiresAt) {
		_ = s.ReleaseExpiredBooking(ctx, booking)
		return nil, ErrBookingExpired
	}
	booking, err := s.bookingRepo.ExtendReservation(booking.ID, time.Now().Add(d))
	if err != nil {
		switch {
		case errors.Is(err, repository.ErrBookingExpired):
			return nil, ErrBookingExpired
		case errors.Is(err, repository.ErrBookingNotReserved):
			return nil, ErrNotReserved
		case errors.Is(err, repository.ErrSeatNotAvailable):
			return nil, ErrSeatNotAvailable
		}
		return nil, fmt.Errorf("extend reservation: %w", err)
	}
	if s.expiryQueue != nil {
		if err := s.expiryQueue.Add(ctx, booking.ID.String(), booking.ExpiresAt); err != nil {
			log.Printf("Warning: failed to extend reservation expiry booking_id=%s: %v", booking.ID, err)
		}
	}
	return booking, nil
}

func (s *BookingService) ensurePaymentIntent(ctx context.Context, booking *models.Booking) (*models.Booking, error) {
	if s.paymentService == nil {
		return booking, nil
	}
	if booking.PaymentIntentID != nil && strings.TrimSpace(*booking.PaymentIntentID) != "" {
		return booking, nil
	}

	result, err := s.paymentService.PreparePaymentIntent(ctx, booking)
	if err != nil {
		return nil, fmt.Errorf("prepare payment intent: %w", err)
	}

	updated, err := s.bookingRepo.SetPaymentIntentID(booking.ID, result.PaymentID)
	if err != nil {
		return nil, fmt.Errorf("store payment intent: %w", err)
	}

	return updated, nil
}

// settlePendingPayment runs before a hold is released and reports whether the customer has
// already paid (then the caller completes the purchase instead of releasing the seat).
// Razorpay orders can't be cancelled, so a payment can still land after the release; then
// completePaidBooking gives the seat back if it is free, and refunds otherwise. If Razorpay
// can't be reached the hold is released anyway, with the same fallback.
func (s *BookingService) settlePendingPayment(ctx context.Context, booking *models.Booking) (paid bool) {
	if !s.paymentService.IsEnabled() || booking.PaymentIntentID == nil || *booking.PaymentIntentID == "" {
		return false
	}
	payment, err := s.paymentService.GetPayment(ctx, *booking.PaymentIntentID)
	if err != nil {
		log.Printf("Warning: could not check payment before releasing booking_id=%s: %v", booking.ID, err)
		return false
	}
	return payment.Status == PaymentSucceeded
}

// ReleaseExpiredBookingByID releases a booking by ID if it's expired and still reserved.
func (s *BookingService) ReleaseExpiredBookingByID(ctx context.Context, bookingID uuid.UUID) error {
	booking, err := s.bookingRepo.FindByID(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotFound) {
			return nil
		}
		return fmt.Errorf("find booking: %w", err)
	}

	if booking.Status != models.BookingStatusReserved {
		return nil
	}

	return s.ReleaseExpiredBooking(ctx, booking)
}

// ReleaseExpiredBooking releases an expired booking, freeing the seat and updating counts.
func (s *BookingService) ReleaseExpiredBooking(ctx context.Context, booking *models.Booking) error {
	if time.Now().Before(booking.ExpiresAt) {
		return nil // extended since it was queued, e.g. while the customer is paying
	}
	if s.settlePendingPayment(ctx, booking) {
		_, err := s.completePaidBooking(ctx, booking)
		return err
	}
	released, err := s.bookingRepo.ReleaseExpiredReservation(booking.ID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotReserved) {
			return nil
		}
		return fmt.Errorf("release expired reservation: %w", err)
	}

	s.markSeatReadPrimary(ctx, booking.UserID, released.EventID)
	s.invalidateCache(ctx, released.EventID)
	s.publishEvent(ctx, "booking.expired", released, map[string]interface{}{"source": "booking_service"})

	return nil
}

// BulkReserve reserves multiple seats for a user in a single operation.
// Seats are processed in parallel chunks. If any reservation fails, all
// successful reservations are rolled back.
func (s *BookingService) BulkReserve(ctx context.Context, userID uuid.UUID, req *models.BulkReserveRequest) ([]*models.Booking, error) {
	seats := req.SeatNumbers
	if len(seats) == 0 {
		return nil, ErrNoSeatsRequested
	}
	if len(seats) > maxBulkSeats {
		return nil, ErrTooManySeats
	}

	chunks := s.chunkSeats(seats, bulkChunkSize)

	type reserveOutcome struct {
		booking *models.Booking
		err     error
	}

	outcomes := make(chan reserveOutcome, len(seats))
	var wg sync.WaitGroup

	for _, chunk := range chunks {
		wg.Add(1)
		go func(seatNumbers []string) {
			defer wg.Done()
			for _, seatNum := range seatNumbers {
				r := &models.ReserveSeatRequest{EventID: req.EventID, SeatNumber: seatNum}
				booking, err := s.ReserveSeat(ctx, userID, r)
				outcomes <- reserveOutcome{booking: booking, err: err}
				if err != nil {
					return
				}
			}
		}(chunk)
	}

	go func() {
		wg.Wait()
		close(outcomes)
	}()

	successful := make([]*models.Booking, 0, len(seats))
	var firstErr error
	for outcome := range outcomes {
		if outcome.err != nil {
			if firstErr == nil {
				firstErr = outcome.err
			}
			continue
		}
		successful = append(successful, outcome.booking)
	}

	if firstErr != nil {
		for _, b := range successful {
			if cancelled, err := s.bookingRepo.CancelReservation(b.ID); err == nil {
				s.invalidateCache(ctx, cancelled.EventID)
				if s.expiryQueue != nil {
					_ = s.expiryQueue.Remove(ctx, cancelled.ID.String())
				}
			}
		}
		return nil, fmt.Errorf("bulk reserve failed: %w", firstErr)
	}

	return successful, nil
}

func (s *BookingService) chunkSeats(seats []string, size int) [][]string {
	chunks := make([][]string, 0, (len(seats)+size-1)/size)
	for i := 0; i < len(seats); i += size {
		end := i + size
		if end > len(seats) {
			end = len(seats)
		}
		chunks = append(chunks, seats[i:end])
	}
	return chunks
}

// GetUserBookings retrieves all bookings for a specific user.
func (s *BookingService) GetUserBookings(userID uuid.UUID) ([]*models.BookingWithDetails, error) {
	bookings, err := s.bookingRepo.FindByUserID(userID)
	if err != nil {
		return nil, fmt.Errorf("find user bookings: %w", err)
	}
	return bookings, nil
}

// GetBookingByID retrieves a booking by ID, verifying the requesting user owns it.
func (s *BookingService) GetBookingByID(userID, bookingID uuid.UUID) (*models.Booking, error) {
	booking, err := s.bookingRepo.FindByID(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotFound) {
			return nil, ErrBookingNotFound
		}
		return nil, fmt.Errorf("find booking: %w", err)
	}

	if booking.UserID != userID {
		return nil, ErrUnauthorized
	}

	return booking, nil
}

// CancelBooking cancels a reserved booking and releases the seat.
func (s *BookingService) CancelBooking(ctx context.Context, userID, bookingID uuid.UUID) error {
	booking, err := s.bookingRepo.FindByID(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotFound) {
			return ErrBookingNotFound
		}
		return fmt.Errorf("find booking: %w", err)
	}

	if booking.UserID != userID {
		return ErrUnauthorized
	}

	if booking.Status != models.BookingStatusReserved {
		return ErrOnlyReservedCancel
	}
	if s.settlePendingPayment(ctx, booking) {
		if _, err := s.completePaidBooking(ctx, booking); err != nil {
			return err
		}
		return ErrOnlyReservedCancel // it was paid, so it is a purchase now
	}

	cancelled, err := s.bookingRepo.CancelReservation(bookingID)
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotReserved) {
			return ErrOnlyReservedCancel
		}
		return fmt.Errorf("cancel reservation: %w", err)
	}

	if s.expiryQueue != nil {
		if err := s.expiryQueue.Remove(ctx, bookingID.String()); err != nil {
			log.Printf("Warning: failed to remove reservation expiry booking_id=%s: %v", bookingID, err)
		}
	}

	s.markSeatReadPrimary(ctx, userID, cancelled.EventID)
	s.invalidateCache(ctx, cancelled.EventID)
	s.publishEvent(ctx, "booking.cancelled", cancelled, map[string]interface{}{"source": "booking_service"})

	return nil
}

func (s *BookingService) markSeatReadPrimary(ctx context.Context, userID, eventID uuid.UUID) {
	database.MarkSeatReadPrimary(ctx, userID, eventID)
}

// CleanupExpiredReservations finds and releases all expired reservations.
func (s *BookingService) CleanupExpiredReservations(ctx context.Context) error {
	expiredBookings, err := s.bookingRepo.FindExpiredReservations()
	if err != nil {
		return fmt.Errorf("find expired reservations: %w", err)
	}

	for _, booking := range expiredBookings {
		if err := s.ReleaseExpiredBooking(ctx, booking); err != nil {
			log.Printf("Error releasing expired booking %s: %v", booking.ID, err)
		}
	}

	return nil
}

func (s *BookingService) publishEvent(ctx context.Context, eventType string, booking *models.Booking, metadata map[string]interface{}) {
	if s.eventPublisher == nil || booking == nil {
		return
	}
	if err := s.eventPublisher.PublishBookingEvent(ctx, eventType, booking, metadata); err != nil {
		log.Printf("Warning: failed to publish booking event type=%s booking_id=%s: %v", eventType, booking.ID, err)
	}
}
