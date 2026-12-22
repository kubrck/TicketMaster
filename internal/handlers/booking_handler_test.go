package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestWriteBookingError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, c := range []struct {
		err    error
		status int
		body   string
	}{
		{services.ErrSeatNotFound, 404, "seat not found"},
		{services.ErrUnauthorized, 404, "booking not found"},
		{services.ErrBookingExpired, 409, "hold ran out"},
		{fmt.Errorf("wrapped: %w", services.ErrTicketLimit), 409, "ticket limit"},
		{services.ErrPaymentNotCompleted, 402, "not been completed"},
		{fmt.Errorf("%w: get order: timeout", services.ErrPaymentFailed), 502, "try again"},
		{errors.New("pq: secret table detail"), 500, `"fallback"`},
	} {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		writeBookingError(ctx, c.err, "fallback")
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%v: got %d %s, want %d containing %q", c.err, w.Code, w.Body, c.status, c.body)
		}
	}
}

// A job's status is only readable by the user who started it.
func TestGetJobStatusOwnership(t *testing.T) {
	gin.SetMode(gin.TestMode)
	q := queue.NewQueue(nil, nil) // in-memory job statuses
	owner, jobID := uuid.New(), uuid.New()
	if err := q.CompleteJob(context.Background(), jobID, owner, uuid.New()); err != nil {
		t.Fatal(err)
	}
	h := &BookingHandler{queue: q}
	for userID, want := range map[uuid.UUID]int{owner: http.StatusOK, uuid.New(): http.StatusNotFound} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Params = gin.Params{{Key: "job_id", Value: jobID.String()}}
		c.Set("user_id", userID)
		h.GetJobStatus(c)
		if w.Code != want {
			t.Errorf("owner=%v: got %d, want %d", userID == owner, w.Code, want)
		}
	}
}
