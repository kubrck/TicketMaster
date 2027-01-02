package handlers

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"event-ticketing-system/internal/middleware"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/services"

	"github.com/gin-gonic/gin"
)

// maxQuestionLength keeps one message from using up the AI's free allowance.
const maxQuestionLength = 500

// AssistantHandler handles the booking assistant's chat.
type AssistantHandler struct {
	assistantService *services.AssistantService
}

func NewAssistantHandler(assistantService *services.AssistantService) *AssistantHandler {
	return &AssistantHandler{assistantService: assistantService}
}

// Chat godoc
// @Summary      Ask the booking assistant
// @Description  Answers the last message, using the earlier ones as context. It can look up events, free seats and the caller's own bookings, but can't hold, pay for or cancel anything: each card lists seats to send to /bookings/reserve.
// @Tags         assistant
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body models.AssistantRequest true "The last messages, oldest first, ending with the question (up to 500 characters)"
// @Success      200 {object} models.AssistantReply
// @Failure      400 {object} map[string]string "Invalid request body"
// @Failure      401 {object} map[string]string "Unauthorized"
// @Failure      429 {object} map[string]string "Too many messages from this IP"
// @Failure      503 {object} map[string]string "The assistant is off, too slow or failing"
// @Router       /assistant/chat [post]
func (h *AssistantHandler) Chat(c *gin.Context) {
	var req models.AssistantRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	for _, m := range req.Messages {
		if strings.TrimSpace(m.Text) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "a message is empty"})
			return
		}
		if m.Role == "user" && utf8.RuneCountInString(m.Text) > maxQuestionLength {
			c.JSON(http.StatusBadRequest, gin.H{"error": "keep each message under 500 characters"})
			return
		}
	}
	if req.Messages[len(req.Messages)-1].Role != "user" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the last message must be the question"})
		return
	}
	loc, err := time.LoadLocation(req.TimeZone)
	if err != nil {
		loc = time.UTC
	}

	userID, err := middleware.GetUserID(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	reply, err := h.assistantService.Chat(c.Request.Context(), userID, req.Messages, loc)
	if err != nil {
		// Always 503, even when the AI provider refuses our key: a 401 would log the fan out.
		if !errors.Is(err, services.ErrAssistantUnavailable) {
			log.Printf("assistant failed: %v", err)
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": services.ErrAssistantUnavailable.Error()})
		return
	}
	c.JSON(http.StatusOK, reply)
}
