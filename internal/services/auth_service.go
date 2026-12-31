package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"
	"event-ticketing-system/internal/utils"
	"event-ticketing-system/pkg/jwt"

	"github.com/google/uuid"
)

// Sentinel errors for auth service operations.
var (
	ErrUserExists     = repository.ErrUserExists
	ErrUserNotFound   = repository.ErrUserNotFound
	ErrInvalidCreds   = errors.New("invalid credentials")
	ErrAlreadyAdmin   = errors.New("user is already an admin")
	ErrAlreadyRegular = errors.New("user is already a regular user")
	// ErrOtherGoogleAccount: the user is already linked to a different Google account.
	ErrOtherGoogleAccount = repository.ErrOtherGoogleAccount
	// ErrGoogleDisabled: GOOGLE_CLIENT_ID isn't set.
	ErrGoogleDisabled = errors.New("google sign-in is not configured")
	// ErrGoogleEmailUnverified: Google hasn't verified the email, so it can't prove who owns the account.
	ErrGoogleEmailUnverified = errors.New("google has not verified this email")
	// ErrGoogleCannotLink: Google doesn't vouch for who owns this email now, so it can't claim the existing account.
	ErrGoogleCannotLink = errors.New("google cannot prove ownership of this email")
)

// AuthService handles authentication and user management operations.
type AuthService struct {
	userRepo *repository.UserRepository
	config   *config.Config
	google   *GoogleVerifier // nil when Google sign-in is off
}

// NewAuthService creates a new AuthService instance.
func NewAuthService(userRepo *repository.UserRepository, cfg *config.Config) *AuthService {
	s := &AuthService{
		userRepo: userRepo,
		config:   cfg,
	}
	if cfg.GoogleClientID != "" {
		s.google = NewGoogleVerifier(cfg.GoogleClientID)
	}
	return s
}

// Register creates a new user account and returns authentication response with JWT token.
func (s *AuthService) Register(ctx context.Context, req *models.RegisterRequest) (*models.AuthResponse, error) {
	_, err := s.userRepo.FindByEmail(ctx, req.Email)
	if err == nil {
		return nil, ErrUserExists
	}
	if !errors.Is(err, repository.ErrUserNotFound) {
		return nil, fmt.Errorf("check existing user: %w", err)
	}

	hashedPassword, err := utils.HashPassword(req.Password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	user := &models.User{
		Email:        req.Email,
		PasswordHash: hashedPassword,
		FullName:     req.FullName,
		Role:         models.RoleUser,
	}

	if err := s.userRepo.Create(ctx, user); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	token, err := jwt.GenerateToken(user.ID, user.Email, string(user.Role), s.config.JWT.Secret, s.config.JWT.ExpiryHours)
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	return &models.AuthResponse{
		User:  user,
		Token: token,
	}, nil
}

// Login authenticates a user and returns authentication response with JWT token.
func (s *AuthService) Login(ctx context.Context, req *models.LoginRequest) (*models.AuthResponse, error) {
	user, err := s.userRepo.FindByEmail(ctx, req.Email)
	if err != nil {
		if errors.Is(err, repository.ErrUserNotFound) {
			utils.CheckPasswordHash(req.Password, "") // take as long as a wrong password
			return nil, ErrInvalidCreds
		}
		return nil, fmt.Errorf("find user: %w", err)
	}

	if !utils.CheckPasswordHash(req.Password, user.PasswordHash) {
		return nil, ErrInvalidCreds
	}

	token, err := jwt.GenerateToken(user.ID, user.Email, string(user.Role), s.config.JWT.Secret, s.config.JWT.ExpiryHours)
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	return &models.AuthResponse{
		User:  user,
		Token: token,
	}, nil
}

// GoogleLogin signs in with a Google ID token. A known Google account signs in directly; otherwise
// the token's email must be verified by Google, and it either links the existing account with
// that email or creates a new one (without a password).
func (s *AuthService) GoogleLogin(ctx context.Context, credential string) (*models.AuthResponse, error) {
	if s.google == nil {
		return nil, ErrGoogleDisabled
	}
	claims, err := s.google.Verify(ctx, credential)
	if err != nil {
		return nil, err
	}

	user, err := s.userRepo.FindByGoogleID(ctx, claims.Subject)
	if errors.Is(err, repository.ErrUserNotFound) {
		user, err = s.linkOrCreateGoogleUser(ctx, claims)
	}
	if err != nil {
		return nil, err
	}

	token, err := jwt.GenerateToken(user.ID, user.Email, string(user.Role), s.config.JWT.Secret, s.config.JWT.ExpiryHours)
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}
	return &models.AuthResponse{User: user, Token: token}, nil
}

func (s *AuthService) linkOrCreateGoogleUser(ctx context.Context, claims *GoogleClaims) (*models.User, error) {
	if !claims.EmailVerified {
		return nil, ErrGoogleEmailUnverified
	}

	user, err := s.userRepo.FindByEmail(ctx, claims.Email)
	if err == nil {
		// Google only vouches for the current owner of Gmail and Workspace addresses; another verified
		// address may have changed hands since the Google account was made (e.g. an ex-employee's work email).
		if !strings.HasSuffix(strings.ToLower(claims.Email), "@gmail.com") && claims.HostedDomain == "" {
			return nil, ErrGoogleCannotLink
		}
		if err := s.userRepo.LinkGoogleID(ctx, user.ID, claims.Subject); err != nil {
			return nil, err
		}
		return user, nil
	}
	if !errors.Is(err, repository.ErrUserNotFound) {
		return nil, fmt.Errorf("find user: %w", err)
	}

	name := claims.Name
	if name == "" {
		name = claims.Email
	}
	user = &models.User{
		Email:    claims.Email,
		FullName: name,
		Role:     models.RoleUser,
		GoogleID: claims.Subject,
	}
	if err := s.userRepo.Create(ctx, user); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	return user, nil
}

// GetUserByID retrieves a user by their UUID.
func (s *AuthService) GetUserByID(ctx context.Context, userID uuid.UUID) (*models.User, error) {
	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("find user: %w", err)
	}
	return user, nil
}

// PromoteToAdmin promotes a regular user to admin role.
func (s *AuthService) PromoteToAdmin(ctx context.Context, userID uuid.UUID) (*models.User, error) {
	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("find user: %w", err)
	}

	if user.Role == models.RoleAdmin {
		return nil, ErrAlreadyAdmin
	}

	if err := s.userRepo.UpdateRole(ctx, userID, models.RoleAdmin); err != nil {
		return nil, fmt.Errorf("update role: %w", err)
	}

	user.Role = models.RoleAdmin
	return user, nil
}

// DemoteToUser demotes an admin to regular user role.
func (s *AuthService) DemoteToUser(ctx context.Context, userID uuid.UUID) (*models.User, error) {
	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("find user: %w", err)
	}

	if user.Role == models.RoleUser {
		return nil, ErrAlreadyRegular
	}

	if err := s.userRepo.UpdateRole(ctx, userID, models.RoleUser); err != nil {
		return nil, fmt.Errorf("update role: %w", err)
	}

	user.Role = models.RoleUser
	return user, nil
}

// ListUsers retrieves all users. This operation is intended for admin use.
func (s *AuthService) ListUsers(ctx context.Context) ([]*models.User, error) {
	users, err := s.userRepo.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	return users, nil
}
