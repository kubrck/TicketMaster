package models

import "time"

// WaitingRoomStatus is one user's view of an event's waiting room.
type WaitingRoomStatus struct {
	Admitted  bool       `json:"admitted"`
	ExpiresAt *time.Time `json:"expires_at"` // when the pass runs out; null without a pass or a waiting room
	Position  int        `json:"position"`   // 1 = next; 0 once admitted
	Length    int        `json:"length"`
}

// SetWaitingRoomRequest: how many people may shop at once; 0 turns the waiting room off.
type SetWaitingRoomRequest struct {
	Size *int `json:"size" binding:"required,min=0,max=10000"`
}
