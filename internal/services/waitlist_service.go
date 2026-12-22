package services

import (
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
)

// WaitlistService lets people queue for a seat of a full event. Handing seats out is part of
// releasing them: see BookingRepository.ReleaseExpiredReservation and CancelReservation.
type WaitlistService struct {
	waitlistRepo *repository.WaitlistRepository
}

func NewWaitlistService(waitlistRepo *repository.WaitlistRepository) *WaitlistService {
	return &WaitlistService{waitlistRepo: waitlistRepo}
}

// Join puts the user at the end of the line and returns their place.
func (s *WaitlistService) Join(userID, eventID uuid.UUID) (*models.WaitlistStatus, error) {
	if err := s.waitlistRepo.Join(userID, eventID); err != nil {
		return nil, err
	}
	return s.waitlistRepo.Status(userID, eventID)
}

func (s *WaitlistService) Leave(userID, eventID uuid.UUID) error {
	return s.waitlistRepo.Leave(userID, eventID)
}

func (s *WaitlistService) Status(userID, eventID uuid.UUID) (*models.WaitlistStatus, error) {
	return s.waitlistRepo.Status(userID, eventID)
}
