package services

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"
	"event-ticketing-system/internal/utils"

	"github.com/google/uuid"
)

// TestLoginTiming: a failed login takes as long for an email without an account, or with a
// Google-only account, as for a wrong password. Otherwise the time tells which emails exist.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run LoginTiming -v
func TestLoginTiming(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	cfg := &config.Config{Database: config.DatabaseConfig{URL: dsn}, JWT: config.JWTConfig{Secret: "test-secret", ExpiryHours: 1}}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	hash, err := utils.HashPassword("right-password")
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.NewString()
	withPassword, googleOnly, unknown := run+"-password@example.com", run+"-google@example.com", run+"-unknown@example.com"
	t.Cleanup(func() { database.DB.Exec(`DELETE FROM users WHERE email LIKE $1`, run+"-%") })
	for email, passwordHash := range map[string]string{withPassword: hash, googleOnly: ""} {
		if _, err := database.DB.Exec(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, $2, 'Test')`, email, passwordHash); err != nil {
			t.Fatal(err)
		}
	}

	auth := NewAuthService(repository.NewUserRepository(), cfg)
	failedLogin := func(email string) time.Duration { // the median of several tries
		var times []time.Duration
		for range 7 {
			start := time.Now()
			_, err := auth.Login(context.Background(), &models.LoginRequest{Email: email, Password: "wrong-password"})
			times = append(times, time.Since(start))
			if !errors.Is(err, ErrInvalidCreds) {
				t.Fatalf("login as %s: %v, want ErrInvalidCreds", email, err)
			}
		}
		slices.Sort(times)
		return times[len(times)/2]
	}

	wrong := failedLogin(withPassword)
	for name, email := range map[string]string{"unknown email": unknown, "Google-only account": googleOnly} {
		got := failedLogin(email)
		t.Logf("%s: %v, wrong password: %v", name, got, wrong)
		if got < wrong/2 || got > wrong*2 {
			t.Errorf("%s takes %v, a wrong password %v: the difference shows whether the account exists", name, got, wrong)
		}
	}
	if _, err := auth.Login(context.Background(), &models.LoginRequest{Email: withPassword, Password: "right-password"}); err != nil {
		t.Errorf("right password: %v", err)
	}
}
