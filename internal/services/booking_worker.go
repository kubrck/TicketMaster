package services

import (
	"context"
	"errors"
	"log"

	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/queue"
)

type BookingWorker struct {
	bookingService *BookingService
	queue          *queue.Queue
}

func NewBookingWorker(
	bookingService *BookingService,
	q *queue.Queue,
) *BookingWorker {
	return &BookingWorker{
		bookingService: bookingService,
		queue:          q,
	}
}

func (w *BookingWorker) StartBookingWorker(ctx context.Context) {
	log.Println("Starting booking worker with ConsumerGroup API...")

	handler := func(ctx context.Context, job *queue.BookingJob, messageID string) error {
		return w.processBookingJob(ctx, job, messageID)
	}

	if err := w.queue.StartBookingConsumer(ctx, handler); err != nil {
		log.Printf("Failed to start booking consumer: %v", err)
	}
}

func (w *BookingWorker) processBookingJob(ctx context.Context, job *queue.BookingJob, messageID string) error {
	if w.queue.IsJobFinished(ctx, job.ID) {
		return nil // redelivered after a crash; it already ran
	}

	req := &models.ReserveSeatRequest{
		EventID:    job.EventID,
		SeatNumber: job.SeatNumber,
	}

	booking, err := w.bookingService.ReserveSeat(ctx, job.UserID, req)
	if err != nil {
		// A definite "no" (seat taken, limit reached) fails the job now; retrying can't change
		// the answer and would fill the dead-letter queue with normal outcomes. Returning nil
		// once the failure is recorded lets the consumer count the message as handled.
		if IsPermanentBookingError(err) {
			return w.queue.FailJob(ctx, job.ID, job.UserID, err.Error())
		}
		return w.queue.HandleBookingJobFailure(ctx, job, err.Error())
	}

	_ = w.queue.CompleteJob(ctx, job.ID, job.UserID, booking.ID)

	log.Printf("Successfully processed booking job %s for user %s, booking %s", job.ID, job.UserID, booking.ID)
	return nil
}

type PurchaseWorker struct {
	bookingService *BookingService
	queue          *queue.Queue
}

func NewPurchaseWorker(
	bookingService *BookingService,
	q *queue.Queue,
) *PurchaseWorker {
	return &PurchaseWorker{
		bookingService: bookingService,
		queue:          q,
	}
}

func (w *PurchaseWorker) StartPurchaseWorker(ctx context.Context) {
	log.Println("Starting purchase worker with ConsumerGroup API...")

	handler := func(ctx context.Context, job *queue.PurchaseJob, messageID string) error {
		return w.processPurchaseJob(ctx, job, messageID)
	}

	if err := w.queue.StartPurchaseConsumer(ctx, handler); err != nil {
		log.Printf("Failed to start purchase consumer: %v", err)
	}
}

func (w *PurchaseWorker) processPurchaseJob(ctx context.Context, job *queue.PurchaseJob, messageID string) error {
	if w.queue.IsJobFinished(ctx, job.ID) {
		return nil // redelivered after a crash; it already ran
	}

	booking, err := w.bookingService.PurchaseBooking(ctx, job.UserID, job.BookingID)
	if err != nil {
		if IsPermanentBookingError(err) {
			return w.queue.FailJob(ctx, job.ID, job.UserID, err.Error())
		}
		return w.queue.HandlePurchaseJobFailure(ctx, job, err.Error())
	}

	_ = w.queue.CompleteJob(ctx, job.ID, job.UserID, booking.ID)

	log.Printf("Successfully processed purchase job %s for booking %s", job.ID, job.BookingID)
	return nil
}

// IsPermanentBookingError reports whether retrying could never succeed. Lock contention
// (ErrSeatBeingBooked) and database errors are temporary, so they are retried.
func IsPermanentBookingError(err error) bool {
	for _, permanent := range []error{
		ErrSeatNotAvailable, ErrNoAvailableSeats, ErrTicketLimit, ErrEventNotFound, ErrSeatNotFound,
		ErrBookingNotFound, ErrUnauthorized, ErrNotReserved, ErrBookingExpired,
		ErrPaymentIntentMissing, ErrPaymentNotCompleted, ErrPaidAfterExpiry,
	} {
		if errors.Is(err, permanent) {
			return true
		}
	}
	return false
}
