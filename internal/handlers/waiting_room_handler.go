package handlers

import (
	"errors"
	"log"
	"net/http"

	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// WaitingRoomHandler handles the line in front of a busy event.
type WaitingRoomHandler struct {
	waitingRoom  *services.WaitingRoomService
	eventService *services.EventService
}

func NewWaitingRoomHandler(waitingRoom *services.WaitingRoomService, eventService *services.EventService) *WaitingRoomHandler {
	return &WaitingRoomHandler{waitingRoom: waitingRoom, eventService: eventService}
}

// CheckIn godoc
// @Summary      Join an event's waiting room, or check in while waiting
// @Description  Call it every few seconds: it keeps your place and answers admitted=true when it is your turn. You then have until expires_at to reserve seats. Someone who stops checking in for 90 seconds loses their place. Events without a waiting room admit everyone.
// @Tags         waiting room
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Success      200 {object} models.WaitingRoomStatus
// @Failure      400 {object} map[string]string "Invalid event ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      404 {object} map[string]string "Event not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waiting-room [post]
func (h *WaitingRoomHandler) CheckIn(c *gin.Context) {
	userID, eventID, ok := userAndEvent(c)
	if !ok {
		return
	}
	status, err := h.waitingRoom.CheckIn(c.Request.Context(), userID, eventID)
	if err != nil {
		writeBookingError(c, err, "could not join the waiting room")
		return
	}
	c.JSON(http.StatusOK, status)
}

// Leave godoc
// @Summary      Leave an event's waiting room
// @Description  Gives up your place in line, or your pass
// @Tags         waiting room
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Success      204
// @Failure      400 {object} map[string]string "Invalid event ID"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waiting-room [delete]
func (h *WaitingRoomHandler) Leave(c *gin.Context) {
	userID, eventID, ok := userAndEvent(c)
	if !ok {
		return
	}
	if err := h.waitingRoom.Leave(c.Request.Context(), userID, eventID); err != nil {
		writeBookingError(c, err, "could not leave the waiting room")
		return
	}
	c.Status(http.StatusNoContent)
}

// SetSize godoc
// @Summary      Turn an event's waiting room on or off (admin only)
// @Description  size is how many people may shop at once; 0 turns the waiting room off
// @Tags         waiting room
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id path string true "Event ID" format(uuid)
// @Param        request body models.SetWaitingRoomRequest true "People inside at once"
// @Success      200 {object} models.Event
// @Failure      400 {object} map[string]string "Invalid event ID or size"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      403 {object} map[string]string "Forbidden - Admin only"
// @Failure      404 {object} map[string]string "Event not found"
// @Failure      500 {object} map[string]string "Internal server error"
// @Router       /events/{id}/waiting-room [put]
func (h *WaitingRoomHandler) SetSize(c *gin.Context) {
	eventID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid event ID"})
		return
	}
	var req models.SetWaitingRoomRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	event, err := h.eventService.SetWaitingRoomSize(c.Request.Context(), eventID, *req.Size)
	if errors.Is(err, services.ErrEventNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}
	if err != nil {
		log.Printf("set waiting room size event_id=%s: %v", eventID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update the waiting room"})
		return
	}
	c.JSON(http.StatusOK, event)
}
