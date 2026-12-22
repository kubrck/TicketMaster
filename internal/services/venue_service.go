package services

import (
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/google/uuid"
)

type VenueService struct {
	venueRepo *repository.VenueRepository
}

func NewVenueService(venueRepo *repository.VenueRepository) *VenueService {
	return &VenueService{
		venueRepo: venueRepo,
	}
}

func (s *VenueService) CreateVenue(req *models.CreateVenueRequest) (*models.Venue, error) {
	venue := &models.Venue{
		Name:      req.Name,
		Address:   req.Address,
		Capacity:  req.Capacity,
		SeatLayout: req.SeatLayout,
	}

	if err := s.venueRepo.Create(venue); err != nil {
		return nil, err
	}

	return venue, nil
}

func (s *VenueService) GetVenueByID(id uuid.UUID) (*models.Venue, error) {
	return s.venueRepo.FindByID(id)
}

func (s *VenueService) ListVenues() ([]*models.Venue, error) {
	return s.venueRepo.ListAll()
}
