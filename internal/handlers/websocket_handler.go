package handlers

import (
	"net/http"

	"event-ticketing-system/internal/websocket"

	"github.com/gin-gonic/gin"
)

// WebSocketHandler handles WebSocket connections.
type WebSocketHandler struct {
	hub *websocket.Hub
}

// NewWebSocketHandler creates a new WebSocket handler.
func NewWebSocketHandler(hub *websocket.Hub) *WebSocketHandler {
	return &WebSocketHandler{
		hub: hub,
	}
}

// HandleWebSocket godoc
// @Summary      Live seat updates (WebSocket)
// @Description  WebSocket for live seat maps (no login needed; open it with a WebSocket client, not Try it out). After connecting, send {"type":"subscribe","event_id":"<uuid>"}. The server then pushes {"type":"seat_update","event_id":...,"seat_id":...,"data":{"status":"reserved|sold|available"}} whenever a seat of that event changes.
// @Tags         realtime
// @Success      101 "Switching Protocols (WebSocket upgrade)"
// @Failure      400 {object} map[string]string "Not a WebSocket request"
// @Router       /ws [get]
func (h *WebSocketHandler) HandleWebSocket(c *gin.Context) {
	conn, err := h.hub.Upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to upgrade connection"})
		return
	}

	h.hub.HandleClient(conn)
}
