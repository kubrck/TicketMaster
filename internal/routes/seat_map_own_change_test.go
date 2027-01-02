package routes

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/websocket"
	"event-ticketing-system/pkg/jwt"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TestSeatMapShowsOwnChange: with a replica that lags, a buyer sees the seat they just held as
// held, while everyone else keeps reading the replica. It goes through the real routes, because
// the route once didn't read the login and so never knew whose map it was.
// Run: TEST_DATABASE_URL=postgres://... TEST_REDIS_URL=redis://localhost:6379 go test ./internal/routes -v
func TestSeatMapShowsOwnChange(t *testing.T) {
	dsn, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL not set")
	}
	cfg := &config.Config{
		Database: config.DatabaseConfig{URL: dsn},
		JWT:      config.JWTConfig{Secret: "test-secret"},
		Booking:  config.BookingConfig{ReservationTimeoutMinutes: 10},
	}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	database.InitSeatReadRouting(client)

	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	buyer, venue, event, over := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	email := "own-change-" + buyer.String() + "@example.com"
	t.Cleanup(func() {
		database.DB.Exec(`DELETE FROM venues WHERE id = $1`, venue)
		database.DB.Exec(`DELETE FROM users WHERE id = $1`, buyer)
	})
	exec(database.DB, `INSERT INTO users (id, email, password_hash, full_name) VALUES ($1, $2, 'not-a-real-hash', 'Buyer')`, buyer, email)
	exec(database.DB, `INSERT INTO venues (id, name, address, capacity) VALUES ($1, 'Test Venue', 'Test', 1)`, venue)
	for id, in := range map[uuid.UUID]time.Duration{event: 24 * time.Hour, over: -24 * time.Hour} {
		exec(database.DB, `INSERT INTO events (id, venue_id, title, event_date, ticket_price, total_seats, available_seats, created_by)
			VALUES ($1, $2, 'Test Event', $3, 10, 1, 1, $4)`, id, venue, time.Now().UTC().Add(in), buyer)
		exec(database.DB, `INSERT INTO seats (event_id, seat_number) VALUES ($1, 'R1-S1')`, id)
	}

	// A lagging replica: one connection that keeps seeing the database as it is now.
	replica, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	replica.SetMaxOpenConns(1)
	exec(replica, `BEGIN ISOLATION LEVEL REPEATABLE READ`)
	exec(replica, `SELECT 1 FROM seats`)
	before := database.ReadDB
	database.ReadDB = replica
	t.Cleanup(func() { database.ReadDB = before; replica.Close() })

	router := SetupRoutes(cfg, client, websocket.NewHubWithConfig(cfg), queue.NewQueue(cfg, client))
	send := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), method, "/api/v1"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	seatStatus := func(token string) string {
		t.Helper()
		w := send("GET", "/events/"+event.String()+"/seats", token, "")
		var got struct{ Seats []struct{ Status string } }
		if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != 200 || err != nil || len(got.Seats) != 1 {
			t.Fatalf("seat map: %d %s", w.Code, w.Body)
		}
		return got.Seats[0].Status
	}
	token, err := jwt.GenerateToken(buyer, email, "user", cfg.JWT.Secret, 1)
	if err != nil {
		t.Fatal(err)
	}

	if got := seatStatus(token); got != "available" {
		t.Fatalf("before the hold: %s", got)
	}
	if w := send("POST", "/bookings/reserve", token, `{"event_id":"`+event.String()+`","seat_numbers":["R1-S1"]}`); w.Code != 201 {
		t.Fatalf("reserve: %d %s", w.Code, w.Body)
	}
	if w := send("POST", "/bookings/reserve", token, `{"event_id":"`+over.String()+`","seat_numbers":["R1-S1"]}`); w.Code != 409 || !strings.Contains(w.Body.String(), "over") {
		t.Errorf("reserving at an event that is over: %d %s, want 409", w.Code, w.Body)
	}
	if got := seatStatus(token); got != "reserved" {
		t.Errorf("the buyer's own map says %s, want reserved", got)
	}
	if w := send("GET", "/bookings/my-bookings", token, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "R1-S1") {
		t.Errorf("My Tickets misses the new hold: %d %s", w.Code, w.Body)
	}
	// Nobody else is sent to the primary, and an unusable token still gets the public map.
	for name, other := range map[string]string{"no login": "", "bad token": "nonsense"} {
		if got := seatStatus(other); got != "available" {
			t.Errorf("%s: %s, want the replica's available", name, got)
		}
	}
}
