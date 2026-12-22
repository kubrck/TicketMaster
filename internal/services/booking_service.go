package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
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
	purchaseProcessingExtension = 2 * time.Minute
	paymentEntryExtension       = 5 * time.Minute // time to type card details
)

// Sentinel errors for booking service operations. Those that start in the repository are the
// same values under this package's names, so callers never need to import the repository.
var (
	ErrBookingNotFound    = repository.ErrBookingNotFound
	ErrNoAvailableSeats   = repository.ErrNoAvailableSeats
	ErrSeatNotFound       = repository.ErrSeatNotFound
	ErrSeatBeingBooked    = repository.ErrSeatAlreadyBooked
	ErrSeatNotAvailable   = repository.ErrSeatNotAvailable
	ErrNotReserved        = repository.ErrBookingNotReserved
	ErrBookingExpired     = repository.ErrBookingExpired
	ErrTicketLimit        = repository.ErrTicketLimitReached
	ErrSeatsAvailable     = repository.ErrSeatsAvailable
	ErrSoldOut            = repository.ErrSoldOut
	ErrAlreadyHolding     = repository.ErrAlreadyHolding
	ErrUnauthorized       = errors.New("unauthorized")
	ErrOnlyReservedCancel = errors.New("only reserved bookings can be cancelled")
	ErrNoSeatsRequested   = errors.New("no seats requested")
	ErrTooManySeats       = fmt.Errorf("maximum %d seats per bulk request", maxBulkSeats)
)

// CacheInvalidator is a callback function type for invalidating event cache.
type CacheInvalidator func(ctx context.Context, eventID uuid.UUID)

type BookingEventPublisher interface {
	PublishBookingEvent(ctx context.Context, eventType string, booking *models.Booking, metadata map[string]interface{}) error
}

// BookingStore is the persistence BookingService needs. Each write is one database
// transaction; those returning several bookings act on the whole group reserved together.
type BookingStore interface {
	CreateReservations(userID, eventID uuid.UUID, seatNumbers []string, expiresAt time.Time) ([]*models.Booking, error)
	FindByID(id uuid.UUID) (*models.Booking, error)
	FindByUserID(userID uuid.UUID) ([]*models.BookingWithDetails, error)
	FindExpiredReservations() ([]*models.Booking, error)
	SetPaymentIntentID(id uuid.UUID, paymentIntentID string) (*models.Booking, error)
	ExtendReservation(id uuid.UUID, extendUntil time.Time) ([]*models.Booking, error)
	CompletePurchase(id uuid.UUID) ([]*models.Booking, error)
	CompletePaidPurchase(id uuid.UUID) ([]*models.Booking, error)
	// These also hand the freed seats to the waitlist, returning the holds made for it.
	CancelReservation(id uuid.UUID, offerUntil time.Time) (released, offers []*models.Booking, err error)
	ReleaseExpiredReservation(id uuid.UUID, offerUntil time.Time) (released, offers []*models.Booking, err error)
}

// PaymentGateway is the payment provider BookingService needs; PaymentService is the Razorpay one.
type PaymentGateway interface {
	IsEnabled() bool
	PreparePaymentIntent(ctx context.Context, group []*models.Booking) (*PaymentResult, error)
	GetPayment(ctx context.Context, orderID string) (*PaymentResult, error)
	RefundPayment(ctx context.Context, orderID string) error
}

// BookingService handles booking-related business logic.
type BookingService struct {
	bookingRepo      BookingStore
	config           *config.Config
	expiryQueue      *queue.ExpiryQueue
	cacheInvalidator CacheInvalidator
	paymentService   PaymentGateway
	eventPublisher   BookingEventPublisher
	endPass          func(ctx context.Context, userID, eventID uuid.UUID)
}

// NewBookingService creates a new BookingService instance.
func NewBookingService(
	bookingRepo BookingStore,
	cfg *config.Config,
	expiryQueue *queue.ExpiryQueue,
	paymentService PaymentGateway,
) *BookingService {
	return &BookingService{
		bookingRepo:    bookingRepo,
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

// SetEndPass sets the function that gives up a buyer's waiting room pass once they hold their seats.
func (s *BookingService) SetEndPass(endPass func(ctx context.Context, userID, eventID uuid.UUID)) {
	s.endPass = endPass
}

func (s *BookingService) invalidateCache(ctx context.Context, eventID uuid.UUID) {
	if s.cacheInvalidator != nil {
		s.cacheInvalidator(ctx, eventID)
	}
}

// ReserveSeat reserves a specific seat for a user with a time-limited hold.
func (s *BookingService) ReserveSeat(ctx context.Context, userID uuid.UUID, req *models.ReserveSeatRequest) (*models.Booking, error) {
	bookings, err := s.reserve(ctx, userID, req.EventID, []string{req.SeatNumber})
	if err != nil {
		return nil, err
	}
	return bookings[0], nil
}

// BulkReserve reserves every requested seat or, if any can't be held, none of them.
func (s *BookingService) BulkReserve(ctx context.Context, userID uuid.UUID, req *models.BulkReserveRequest) ([]*models.Booking, error) {
	if len(req.SeatNumbers) == 0 {
		return nil, ErrNoSeatsRequested
	}
	if len(req.SeatNumbers) > maxBulkSeats {
		return nil, ErrTooManySeats
	}
	return s.reserve(ctx, userID, req.EventID, req.SeatNumbers)
}

// reserve holds the seats in one transaction. Everything after it runs only once they are
// committed, so live seat maps never show a hold that was rolled back.
func (s *BookingService) reserve(ctx context.Context, userID, eventID uuid.UUID, seatNumbers []string) ([]*models.Booking, error) {
	bookings, err := s.bookingRepo.CreateReservations(userID, eventID, seatNumbers, s.newHoldExpiry())
	if err != nil {
		return nil, err // shown to the user as is
	}
	s.afterHeld(ctx, bookings)
	if s.endPass != nil {
		s.endPass(ctx, userID, eventID)
	}
	return bookings, nil
}

func (s *BookingService) newHoldExpiry() time.Time {
	return time.Now().Add(s.config.Booking.ReservationTimeout())
}

// afterHeld runs once seats were held, by a buyer or for the waitlist, after the commit.
func (s *BookingService) afterHeld(ctx context.Context, bookings []*models.Booking) {
	if s.expiryQueue != nil {
		for _, booking := range bookings {
			if err := s.expiryQueue.Add(ctx, booking.ID.String(), booking.ExpiresAt); err != nil {
				log.Printf("Warning: failed to enqueue reservation expiry booking_id=%s: %v", booking.ID, err)
			}
		}
	}

	for _, booking := range bookings {
		s.markSeatReadPrimary(ctx, booking.UserID, booking.EventID)
		s.invalidateCache(ctx, booking.EventID)
		s.publishEvent(ctx, "booking.reserved", booking, map[string]interface{}{"source": "booking_service"})
	}
}

// StartPayment returns the Razorpay order the browser's checkout pays, and extends the hold
// so the seats can't lapse while the customer is paying. It covers every seat reserved together.
func (s *BookingService) StartPayment(ctx context.Context, userID, bookingID uuid.UUID) (*PaymentResult, error) {
	booking, err := s.findOwnBooking(userID, bookingID)
	if err != nil {
		return nil, err
	}
	if booking.Status != models.BookingStatusReserved {
		return nil, notHeldError(booking)
	}
	group, err := s.extendHold(ctx, booking, paymentEntryExtension)
	if err != nil {
		return nil, err
	}
	if booking, err = s.ensurePaymentIntent(ctx, group); err != nil {
		return nil, err
	}
	return s.paymentService.GetPayment(ctx, *booking.PaymentIntentID)
}

// PurchaseBooking completes the purchase of a reserved booking and every seat reserved with it. With Razorpay it records a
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
		return nil, notHeldError(booking)
	}
	if time.Now().After(booking.ExpiresAt) {
		_ = s.ReleaseExpiredBooking(ctx, booking)
		return nil, ErrBookingExpired
	}
	group, err := s.extendHold(ctx, booking, purchaseProcessingExtension)
	if err != nil {
		return nil, err
	}
	if _, err = s.ensurePaymentIntent(ctx, group); err != nil {
		return nil, err
	}
	if group, err = s.bookingRepo.CompletePurchase(bookingID); err != nil {
		return nil, err
	}
	s.afterHoldEnded(ctx, group, "booking.purchased")
	return bookingIn(group, bookingID), nil
}

// completePaidBooking records the sale once Razorpay reports the order paid. A hold that
// ran out still gets its seat if nobody took it; otherwise the payment is refunded.
func (s *BookingService) completePaidBooking(ctx context.Context, booking *models.Booking) (*models.Booking, error) {
	if booking.Status == models.BookingStatusPurchased {
		return booking, nil
	}
	if booking.PaymentIntentID == nil || strings.TrimSpace(*booking.PaymentIntentID) == "" {
		if booking.Status != models.BookingStatusReserved {
			return nil, notHeldError(booking)
		}
		return nil, ErrPaymentIntentMissing
	}
	payment, err := s.paymentService.GetPayment(ctx, *booking.PaymentIntentID)
	if err != nil {
		return nil, err
	}
	if payment.Status == PaymentRefunded {
		return nil, ErrPaidAfterExpiry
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
	s.afterHoldEnded(ctx, purchased, "booking.purchased")
	return bookingIn(purchased, booking.ID), nil
}

// afterHoldEnded runs once a group was purchased, cancelled or expired, after the commit.
func (s *BookingService) afterHoldEnded(ctx context.Context, group []*models.Booking, eventType string) {
	if s.expiryQueue != nil {
		for _, booking := range group {
			if err := s.expiryQueue.Remove(ctx, booking.ID.String()); err != nil {
				log.Printf("Warning: failed to remove reservation expiry booking_id=%s: %v", booking.ID, err)
			}
		}
	}
	s.markSeatReadPrimary(ctx, group[0].UserID, group[0].EventID)
	s.invalidateCache(ctx, group[0].EventID)
	for _, booking := range group {
		s.publishEvent(ctx, eventType, booking, map[string]interface{}{"source": "booking_service"})
	}
}

func bookingIn(group []*models.Booking, id uuid.UUID) *models.Booking {
	for _, booking := range group {
		if booking.ID == id {
			return booking
		}
	}
	return group[0]
}

func (s *BookingService) findOwnBooking(userID, bookingID uuid.UUID) (*models.Booking, error) {
	booking, err := s.bookingRepo.FindByID(bookingID)
	if err != nil {
		return nil, err
	}
	if booking.UserID != userID {
		return nil, ErrUnauthorized
	}
	return booking, nil
}

// notHeldError says why a booking that isn't reserved can't be paid for.
func notHeldError(booking *models.Booking) error {
	if booking.Status == models.BookingStatusExpired {
		return ErrBookingExpired
	}
	return ErrNotReserved
}

// extendHold keeps a reservation, and those made with it, alive for at least d more (never shortens it).
func (s *BookingService) extendHold(ctx context.Context, booking *models.Booking, d time.Duration) ([]*models.Booking, error) {
	if time.Now().After(booking.ExpiresAt) {
		_ = s.ReleaseExpiredBooking(ctx, booking)
		return nil, ErrBookingExpired
	}
	group, err := s.bookingRepo.ExtendReservation(booking.ID, time.Now().Add(d))
	if err != nil {
		return nil, err
	}
	if s.expiryQueue != nil {
		for _, booking := range group {
			if err := s.expiryQueue.Add(ctx, booking.ID.String(), booking.ExpiresAt); err != nil {
				log.Printf("Warning: failed to extend reservation expiry booking_id=%s: %v", booking.ID, err)
			}
		}
	}
	return group, nil
}

func (s *BookingService) ensurePaymentIntent(ctx context.Context, group []*models.Booking) (*models.Booking, error) {
	booking := group[0]
	if s.paymentService == nil {
		return booking, nil
	}
	if booking.PaymentIntentID != nil && strings.TrimSpace(*booking.PaymentIntentID) != "" {
		return booking, nil
	}

	result, err := s.paymentService.PreparePaymentIntent(ctx, group)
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
	released, offers, err := s.bookingRepo.ReleaseExpiredReservation(booking.ID, s.newHoldExpiry())
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotReserved) {
			return nil
		}
		return fmt.Errorf("release expired reservation: %w", err)
	}

	s.afterHoldEnded(ctx, released, "booking.expired")
	s.afterHeld(ctx, offers)
	return nil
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
	return s.findOwnBooking(userID, bookingID)
}

// CancelBooking cancels a reserved booking, and those made with it, and releases the seats.
func (s *BookingService) CancelBooking(ctx context.Context, userID, bookingID uuid.UUID) error {
	booking, err := s.findOwnBooking(userID, bookingID)
	if err != nil {
		return err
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

	cancelled, offers, err := s.bookingRepo.CancelReservation(bookingID, s.newHoldExpiry())
	if err != nil {
		if errors.Is(err, repository.ErrBookingNotReserved) {
			return ErrOnlyReservedCancel
		}
		return fmt.Errorf("cancel reservation: %w", err)
	}

	s.afterHoldEnded(ctx, cancelled, "booking.cancelled")
	s.afterHeld(ctx, offers)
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
