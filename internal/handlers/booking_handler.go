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
// @Failure      404 {object} map[string]string "Event or seat not found"
// @Failure      409 {object} map[string]string "Seat not available, or ticket limit reached"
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
		writeBookingError(c, err, "reservation failed")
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

// bookingErrors maps every expected booking error to its status, in one place so that the same
// problem gets the same answer from every endpoint.
var bookingErrors = []struct {
	err    error
	status int
}{
	{services.ErrNoSeatsRequested, http.StatusBadRequest},
	{services.ErrTooManySeats, http.StatusBadRequest},
	{services.ErrPaymentNotCompleted, http.StatusPaymentRequired},
	{services.ErrBookingNotFound, http.StatusNotFound},
	{services.ErrEventNotFound, http.StatusNotFound},
	{services.ErrSeatNotFound, http.StatusNotFound},
	// 409: the request is valid, but the seat's or booking's current state doesn't allow it.
	{services.ErrSeatBeingBooked, http.StatusConflict},
	{services.ErrSeatNotAvailable, http.StatusConflict},
	{services.ErrNoAvailableSeats, http.StatusConflict},
	{services.ErrTicketLimit, http.StatusConflict},
	{services.ErrSeatsAvailable, http.StatusConflict},
	{services.ErrSoldOut, http.StatusConflict},
	{services.ErrAlreadyHolding, http.StatusConflict},
	{services.ErrNotReserved, http.StatusConflict},
	{services.ErrBookingExpired, http.StatusConflict},
	{services.ErrOnlyReservedCancel, http.StatusConflict},
	{services.ErrPaymentIntentMissing, http.StatusConflict},
	{services.ErrPaidAfterExpiry, http.StatusConflict},
}

// writeBookingError answers with the status for err. Anything unexpected is logged and hidden
// behind fallback, so database details never reach the client.
func writeBookingError(c *gin.Context, err error, fallback string) {
	if errors.Is(err, services.ErrUnauthorized) {
		err = services.ErrBookingNotFound // someone else's booking: don't confirm that it exists
	}
	for _, known := range bookingErrors {
		if errors.Is(err, known.err) {
			c.JSON(known.status, gin.H{"error": known.err.Error()})
			return
		}
	}
	log.Printf("%s: %v", fallback, err)
	if errors.Is(err, services.ErrPaymentFailed) {
		c.JSON(http.StatusBadGateway, gin.H{"error": "the payment provider could not be reached, try again"})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": fallback})
}

// PurchaseBooking godoc
// @Summary      Purchase a booking
// @Description  Records the purchase of a reserved booking, and every seat reserved with it, once its Razorpay order is paid (simulated without Razorpay keys)
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        Idempotency-Key header string false "Idempotency key to prevent duplicate charges"
// @Param        request body models.PurchaseBookingRequest true "Purchase details"
// @Success      200 {object} models.Booking "Purchase completed successfully"
// @Success      202 {object} map[string]interface{} "Request accepted for async processing"
// @Failure      400 {object} map[string]string "Invalid request"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      402 {object} map[string]string "The Razorpay order has not been paid"
// @Failure      404 {object} map[string]string "Booking not found, or not yours"
// @Failure      409 {object} map[string]string "Booking expired or not reserved, or the idempotency key is in use by a request in progress"
// @Failure      422 {object} map[string]string "Idempotency key already used with a different request body"
// @Failure      502 {object} map[string]string "Payment provider unreachable"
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
		writeBookingError(c, err, "purchase failed")
		return
	}

	c.JSON(http.StatusOK, booking)
}

// StartPayment godoc
// @Summary      Start paying for a held seat
// @Description  Returns one Razorpay order for all seats reserved together, and extends the hold. Without Razorpay configured it returns simulated=true and the client calls /bookings/purchase directly.
// @Tags         bookings
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Booking ID"
// @Success      200 {object} map[string]interface{}
// @Failure      400 {object} map[string]string "Invalid booking ID"
// @Failure      404 {object} map[string]string "Booking not found, or not yours"
// @Failure      409 {object} map[string]string "Booking expired or not reserved"
// @Failure      502 {object} map[string]string "Payment provider unreachable"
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
		writeBookingError(c, err, "could not start the payment")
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

// RazorpayWebhook godoc
// @Summary      Razorpay webhook (called by Razorpay)
// @Description  Records orders Razorpay reports as paid, for when the browser closed before telling us. Razorpay retries anything but a 2xx, so only temporary failures get a 500.
// @Tags         webhooks
// @Accept       json
// @Param        X-Razorpay-Signature header string true "Hex HMAC-SHA256 of the raw body"
// @Success      200
// @Failure      400 {object} map[string]string "Invalid signature or body"
// @Failure      404 {object} map[string]string "Webhooks not configured"
// @Failure      500
// @Router       /webhooks/razorpay [post]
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
// @Description  Reserves every requested seat in one transaction, or none of them. The bookings share a group_id and are paid, cancelled and expired together.
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body models.BulkReserveRequest true "Bulk reservation details (max 10 seats)"
// @Success      201 {object} map[string]interface{} "Bulk reservation completed"
// @Failure      400 {object} map[string]string "Invalid request or too many seats"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Event or seat not found"
// @Failure      409 {object} map[string]string "A seat is not available, or ticket limit reached"
// @Failure      429 {object} map[string]string "Too many requests (rate limited)"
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
		writeBookingError(c, err, "bulk reservation failed")
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"message":  "bulk reservation completed",
		"count":    len(bookings),
		"bookings": bookings,
	})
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
// @Description  Cancels a reserved booking and every seat reserved with it, and releases the seats
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Booking ID" format(uuid)
// @Success      200 {object} map[string]string "Booking cancelled successfully"
// @Failure      400 {object} map[string]string "Invalid booking ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Booking not found, or not yours"
// @Failure      409 {object} map[string]string "Only reserved bookings can be cancelled"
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
		writeBookingError(c, err, "cancellation failed")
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
		writeBookingError(c, err, "failed to get booking")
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

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	status, err := h.queue.GetJobStatus(c.Request.Context(), jobID)
	if errors.Is(err, queue.ErrJobNotFound) || (err == nil && status.UserID != userID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}
	if err != nil {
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
