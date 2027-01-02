package models

import (
	"time"

	"github.com/google/uuid"
)

// AssistantMessage is one line of the chat, as the page shows it.
type AssistantMessage struct {
	Role string `json:"role" binding:"required,oneof=user assistant"`
	Text string `json:"text" binding:"required,max=2000"`
}

// AssistantRequest carries the recent chat, oldest first: the server keeps none of it.
type AssistantRequest struct {
	Messages []AssistantMessage `json:"messages" binding:"required,min=1,max=10,dive"`
	TimeZone string             `json:"time_zone"` // e.g. Asia/Kolkata, so "Saturday" means the fan's Saturday
}

// SeatOption is one place where the whole group can sit side by side.
type SeatOption struct {
	SeatNumbers []string `json:"seat_numbers"`
	TotalPrice  float64  `json:"total_price"`
}

// SeatCard is a seat search the fan can act on. It is built from the seat map, never from the AI's text.
type SeatCard struct {
	EventID        uuid.UUID    `json:"event_id"`
	EventTitle     string       `json:"event_title"`
	EventDate      time.Time    `json:"event_date"`
	HasWaitingRoom bool         `json:"has_waiting_room"` // then seats can only be held from the event page
	Options        []SeatOption `json:"options"`
}

type AssistantReply struct {
	Text  string     `json:"text"`
	Cards []SeatCard `json:"cards"`
}
