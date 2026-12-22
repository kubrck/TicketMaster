package handlers

import (
	"net/http"

	"event-ticketing-system/internal/middleware"
	"event-ticketing-system/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// WaitlistHandler handles the waitlist of a full event.
type WaitlistHandler struct {
	waitlistService *services.WaitlistService
}

func NewWaitlistHandler(waitlistService *services.WaitlistService) *WaitlistHandler {
	return &WaitlistHandler{waitlistService: waitlistService}
}

// Join godoc
// @Summary      Join an event's waitlist
// @Description  Only while no seat is available and some are held but not paid for. When a held seat comes back it is held for the first person in line, who then has the usual time to pay. Joining twice keeps the first place.
// @Tags         waitlist
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Success      200 {object} models.WaitlistStatus
// @Failure      400 {object} map[string]string "Invalid event ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Event not found"
// @Failure      409 {object} map[string]string "Seats are available, every seat is paid for, you hold unpaid seats, or ticket limit reached"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waitlist [post]
func (h *WaitlistHandler) Join(c *gin.Context) {
	userID, eventID, ok := userAndEvent(c)
	if !ok {
		return
	}
	status, err := h.waitlistService.Join(userID, eventID)
	if err != nil {
		writeBookingError(c, err, "could not join the waitlist")
		return
	}
	c.JSON(http.StatusOK, status)
}

// Status godoc
// @Summary      Your place on an event's waitlist
// @Description  position is 0 when you aren't in line; offer is the seat now held for you, or null
// @Tags         waitlist
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Success      200 {object} models.WaitlistStatus
// @Failure      400 {object} map[string]string "Invalid event ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Event not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waitlist [get]
func (h *WaitlistHandler) Status(c *gin.Context) {
	userID, eventID, ok := userAndEvent(c)
	if !ok {
		return
	}
	status, err := h.waitlistService.Status(userID, eventID)
	if err != nil {
		writeBookingError(c, err, "could not get the waitlist")
		return
	}
	c.JSON(http.StatusOK, status)
}

// Leave godoc
// @Summary      Leave an event's waitlist
// @Tags         waitlist
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Success      204
// @Failure      400 {object} map[string]string "Invalid event ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waitlist [delete]
func (h *WaitlistHandler) Leave(c *gin.Context) {
	userID, eventID, ok := userAndEvent(c)
	if !ok {
		return
	}
	if err := h.waitlistService.Leave(userID, eventID); err != nil {
		writeBookingError(c, err, "could not leave the waitlist")
		return
	}
	c.Status(http.StatusNoContent)
}

// userAndEvent reads the caller and the event ID in the path, answering the request if either is bad.
func userAndEvent(c *gin.Context) (userID, eventID uuid.UUID, ok bool) {
	eventID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid event ID"})
		return uuid.Nil, uuid.Nil, false
	}
	userID, err = middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return uuid.Nil, uuid.Nil, false
	}
	return userID, eventID, true
}
