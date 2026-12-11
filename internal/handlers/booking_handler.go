package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/middleware"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/repository"
	"event-ticketing-system/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const enqueueTimeout = 3 * time.Second

// BookingHandler handles booking-related HTTP requests.
type BookingHandler struct {
	bookingService *services.BookingService
	queue          *queue.Queue
	razorpay       config.RazorpayConfig
}

// NewBookingHandler creates a new BookingHandler instance.
func NewBookingHandler(bookingService *services.BookingService, q *queue.Queue, razorpay config.RazorpayConfig) *BookingHandler {
	return &BookingHandler{
		bookingService: bookingService,
		queue:          q,
		razorpay:       razorpay,
	}
}

// ReserveSeat godoc
// @Summary      Reserve a seat
// @Description  Reserves a seat for the authenticated user. Returns immediately with job ID if async processing is enabled.
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body models.ReserveSeatRequest true "Seat reservation details"
// @Success      201 {object} models.Booking "Seat reserved successfully"
// @Success      202 {object} map[string]interface{} "Request accepted for async processing"
// @Failure      400 {object} map[string]string "Invalid request"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Event not found"
// @Failure      409 {object} map[string]string "Seat not available or already booked"
// @Failure      429 {object} map[string]string "Too many requests (rate limited)"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /bookings/reserve [post]
func (h *BookingHandler) ReserveSeat(c *gin.Context) {
	var req models.ReserveSeatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	if h.queue != nil {
		job := &queue.BookingJob{
			UserID:     userID,
			EventID:    req.EventID,
			SeatNumber: req.SeatNumber,
		}

		if err := h.enqueue(c, func(ctx context.Context) error { return h.queue.EnqueueBookingJob(ctx, job) }); err == nil {
			c.JSON(http.StatusAccepted, gin.H{
				"message": "booking request received, processing...",
				"job_id":  job.ID,
			})
			return
		}
	}

	booking, err := h.bookingService.ReserveSeat(c.Request.Context(), userID, &req)
	if err != nil {
		h.handleReservationError(c, err)
		return
	}

	c.JSON(http.StatusCreated, booking)
}

// enqueue hands a job to Kafka, but gives up quickly so the caller can process it synchronously:
// a free-tier broker that is powered off must not take bookings down with it. The frontend
// accepts both the 202 job response and the synchronous result.
func (h *BookingHandler) enqueue(c *gin.Context, send func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(c.Request.Context(), enqueueTimeout)
	defer cancel()
	err := send(ctx)
	if err != nil {
		log.Printf("Kafka enqueue failed, processing synchronously: %v", err)
	}
	return err
}

func (h *BookingHandler) handleReservationError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrSeatBeingBooked),
		errors.Is(err, services.ErrSeatNotAvailable),
		errors.Is(err, services.ErrNoAvailableSeats),
		errors.Is(err, services.ErrTicketLimit):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, repository.ErrEventNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "reservation failed"})
	}
}

// PurchaseBooking godoc
// @Summary      Purchase a booking
// @Description  Records the purchase of a reserved booking once its Razorpay order is paid (simulated without Razorpay keys)
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        Idempotency-Key header string false "Idempotency key to prevent duplicate charges"
// @Param        request body models.PurchaseBookingRequest true "Purchase details"
// @Success      200 {object} models.Booking "Purchase completed successfully"
// @Success      202 {object} map[string]interface{} "Request accepted for async processing"
// @Failure      400 {object} map[string]string "Booking expired or invalid status"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      403 {object} map[string]string "Not authorized to purchase this booking"
// @Failure      404 {object} map[string]string "Booking not found"
// @Failure      500 {object} map[string]string "Internal server error or payment failed"
// @Router       /bookings/purchase [post]
func (h *BookingHandler) PurchaseBooking(c *gin.Context) {
	var req models.PurchaseBookingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	idempotencyKey := c.GetHeader("Idempotency-Key")
	if idempotencyKey == "" && req.IdempotencyKey != "" {
		idempotencyKey = req.IdempotencyKey
	}

	if h.queue != nil {
		job := &queue.PurchaseJob{
			UserID:         userID,
			BookingID:      req.BookingID,
			IdempotencyKey: idempotencyKey,
		}

		if err := h.enqueue(c, func(ctx context.Context) error { return h.queue.EnqueuePurchaseJob(ctx, job) }); err == nil {
			c.JSON(http.StatusAccepted, gin.H{
				"message": "purchase request received, processing...",
				"job_id":  job.ID,
			})
			return
		}
	}

	booking, err := h.bookingService.PurchaseBooking(c.Request.Context(), userID, req.BookingID)
	if err != nil {
		h.handlePurchaseError(c, err)
		return
	}

	c.JSON(http.StatusOK, booking)
}

func (h *BookingHandler) handlePurchaseError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrBookingExpired),
		errors.Is(err, services.ErrNotReserved):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, services.ErrBookingNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "booking not found"})
	case errors.Is(err, services.ErrUnauthorized):
		c.JSON(http.StatusForbidden, gin.H{"error": "unauthorized"})
	case errors.Is(err, services.ErrPaymentNotCompleted):
		c.JSON(http.StatusPaymentRequired, gin.H{"error": err.Error()})
	case errors.Is(err, services.ErrPaymentIntentMissing):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, services.ErrPaidAfterExpiry),
		errors.Is(err, services.ErrSeatNotAvailable):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, services.ErrPaymentFailed):
		c.JSON(http.StatusBadGateway, gin.H{"error": "the payment provider could not be reached, try again"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "purchase failed"})
	}
}

// StartPayment godoc
// @Summary      Start paying for a held seat
// @Description  Returns the Razorpay order the browser's checkout pays, and extends the hold. Without Razorpay configured it returns simulated=true and the client calls /bookings/purchase directly.
// @Tags         bookings
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Booking ID"
// @Success      200 {object} map[string]interface{}
// @Failure      400 {object} map[string]string
// @Failure      404 {object} map[string]string
// @Router       /bookings/{id}/payment [post]
func (h *BookingHandler) StartPayment(c *gin.Context) {
	bookingID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid booking ID"})
		return
	}
	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	payment, err := h.bookingService.StartPayment(c.Request.Context(), userID, bookingID)
	if err != nil {
		h.handlePurchaseError(c, err)
		return
	}
	if !h.razorpay.IsConfigured() {
		c.JSON(http.StatusOK, gin.H{"simulated": true})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"order_id": payment.PaymentID,
		"key_id":   h.razorpay.KeyID, // public: Razorpay's checkout needs it in the browser
		"amount":   payment.Amount,
		"currency": payment.Currency,
		"status":   payment.Status,
	})
}

// RazorpayWebhook records orders Razorpay reports as paid, for when the browser closed before
// telling us. Razorpay retries anything but a 2xx, so only temporary failures get a 500.
func (h *BookingHandler) RazorpayWebhook(c *gin.Context) {
	if h.razorpay.WebhookSecret == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "razorpay webhooks are not configured"})
		return
	}
	payload, err := io.ReadAll(c.Request.Body) // capped at 1 MB by the router
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unreadable body"})
		return
	}
	if !validRazorpaySignature(payload, c.GetHeader("X-Razorpay-Signature"), h.razorpay.WebhookSecret) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid signature"})
		return
	}

	var event struct {
		Event   string `json:"event"`
		Payload struct {
			Order struct {
				Entity struct {
					ID    string          `json:"id"`
					Notes json.RawMessage `json:"notes"` // an object, or [] when empty
				} `json:"entity"`
			} `json:"order"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid event"})
		return
	}
	if event.Event != "order.paid" {
		c.Status(http.StatusOK)
		return
	}
	var notes map[string]string
	_ = json.Unmarshal(event.Payload.Order.Entity.Notes, &notes)
	bookingID, bookingErr := uuid.Parse(notes["booking_id"])
	userID, userErr := uuid.Parse(notes["user_id"])
	if bookingErr != nil || userErr != nil {
		c.Status(http.StatusOK) // not a booking order
		return
	}

	if h.queue != nil {
		job := &queue.PurchaseJob{UserID: userID, BookingID: bookingID, IdempotencyKey: "razorpay-" + event.Payload.Order.Entity.ID}
		if err := h.enqueue(c, func(ctx context.Context) error { return h.queue.EnqueuePurchaseJob(ctx, job) }); err == nil {
			c.Status(http.StatusOK)
			return
		}
	}
	if _, err := h.bookingService.PurchaseBooking(c.Request.Context(), userID, bookingID); err != nil && !services.IsPermanentBookingError(err) {
		log.Printf("Razorpay webhook: purchase booking_id=%s failed, Razorpay will retry: %v", bookingID, err)
		c.Status(http.StatusInternalServerError)
		return
	}
	c.Status(http.StatusOK)
}

// validRazorpaySignature checks X-Razorpay-Signature: hex HMAC-SHA256 of the raw body.
func validRazorpaySignature(body []byte, signature, secret string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return signature != "" && hmac.Equal([]byte(expected), []byte(signature))
}

// BulkReserve godoc
// @Summary      Reserve multiple seats
// @Description  Reserves multiple seats for the authenticated user in a single operation
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body models.BulkReserveRequest true "Bulk reservation details (max 10 seats)"
// @Success      201 {object} map[string]interface{} "Bulk reservation completed"
// @Failure      400 {object} map[string]string "Invalid request or too many seats"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      409 {object} map[string]string "Some seats not available"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /bookings/bulk-reserve [post]
func (h *BookingHandler) BulkReserve(c *gin.Context) {
	var req models.BulkReserveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	bookings, err := h.bookingService.BulkReserve(c.Request.Context(), userID, &req)
	if err != nil {
		h.handleBulkReserveError(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"message":  "bulk reservation completed",
		"count":    len(bookings),
		"bookings": bookings,
	})
}

func (h *BookingHandler) handleBulkReserveError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, services.ErrNoSeatsRequested),
		errors.Is(err, services.ErrTooManySeats),
		errors.Is(err, repository.ErrEventNotFound),
		errors.Is(err, services.ErrNoAvailableSeats):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, services.ErrSeatBeingBooked),
		errors.Is(err, services.ErrSeatNotAvailable),
		errors.Is(err, services.ErrTicketLimit):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	default: // don't echo database errors to the client
		c.JSON(http.StatusInternalServerError, gin.H{"error": "bulk reservation failed"})
	}
}

// GetMyBookings godoc
// @Summary      Get user's bookings
// @Description  Returns all bookings for the authenticated user
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Success      200 {array} models.BookingWithDetails
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /bookings/my-bookings [get]
func (h *BookingHandler) GetMyBookings(c *gin.Context) {
	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	bookings, err := h.bookingService.GetUserBookings(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get bookings"})
		return
	}

	c.JSON(http.StatusOK, bookings)
}

// CancelBooking godoc
// @Summary      Cancel a booking
// @Description  Cancels a reserved booking and releases the seat
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Booking ID" format(uuid)
// @Success      200 {object} map[string]string "Booking cancelled successfully"
// @Failure      400 {object} map[string]string "Invalid booking ID or cannot cancel"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      403 {object} map[string]string "Not authorized to cancel this booking"
// @Failure      404 {object} map[string]string "Booking not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /bookings/{id} [delete]
func (h *BookingHandler) CancelBooking(c *gin.Context) {
	bookingID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid booking ID"})
		return
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	if err := h.bookingService.CancelBooking(c.Request.Context(), userID, bookingID); err != nil {
		switch {
		case errors.Is(err, services.ErrBookingNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "booking not found"})
		case errors.Is(err, services.ErrOnlyReservedCancel):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		case errors.Is(err, services.ErrUnauthorized):
			c.JSON(http.StatusForbidden, gin.H{"error": "unauthorized"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "cancellation failed"})
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "booking cancelled successfully"})
}

// GetBooking godoc
// @Summary      Get booking by ID
// @Description  Returns a specific booking by ID for the authenticated user
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Booking ID" format(uuid)
// @Success      200 {object} models.Booking
// @Failure      400 {object} map[string]string "Invalid booking ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Booking not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /bookings/{id} [get]
func (h *BookingHandler) GetBooking(c *gin.Context) {
	bookingID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid booking ID"})
		return
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	booking, err := h.bookingService.GetBookingByID(userID, bookingID)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrBookingNotFound),
			errors.Is(err, services.ErrUnauthorized):
			c.JSON(http.StatusNotFound, gin.H{"error": "booking not found"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get booking"})
		}
		return
	}

	c.JSON(http.StatusOK, booking)
}

// GetJobStatus godoc
// @Summary      Get async job status
// @Description  Returns the status of an async booking/purchase job
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        job_id path string true "Job ID" format(uuid)
// @Success      200 {object} queue.JobStatus
// @Failure      400 {object} map[string]string "Invalid job ID"
// @Failure      404 {object} map[string]string "Job not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Failure      503 {object} map[string]string "Async processing not available"
// @Router       /bookings/job/{job_id} [get]
func (h *BookingHandler) GetJobStatus(c *gin.Context) {
	jobID, err := uuid.Parse(c.Param("job_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid job ID"})
		return
	}

	if h.queue == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "async processing not available"})
		return
	}

	status, err := h.queue.GetJobStatus(c.Request.Context(), jobID)
	if err != nil {
		if errors.Is(err, queue.ErrJobNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get job status"})
		return
	}

	c.JSON(http.StatusOK, status)
}

// GetQueueMetrics godoc
// @Summary      Get queue metrics
// @Description  Returns queue depth and pending-message metrics for admin operations
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Success      200 {object} queue.QueueMetrics
// @Failure      500 {object} map[string]string "Internal server error"
// @Failure      503 {object} map[string]string "Async processing not available"
// @Router       /admin/queue-metrics [get]
func (h *BookingHandler) GetQueueMetrics(c *gin.Context) {
	if h.queue == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "async processing not available"})
		return
	}

	metrics, err := h.queue.GetMetrics(c.Request.Context(), "booking-workers", "purchase-workers")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get queue metrics"})
		return
	}

	c.JSON(http.StatusOK, metrics)
}
