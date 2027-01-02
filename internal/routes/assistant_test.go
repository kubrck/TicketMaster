package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/queue"
	"event-ticketing-system/internal/websocket"
	"event-ticketing-system/pkg/jwt"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TestAssistant runs the chat through the real routes with a stand-in for the AI: what it is told,
// what the fan gets back, and every way it can fail. How well the real AI understands people is
// measured by TestAssistantEval.
// Run: TEST_DATABASE_URL=postgres://... TEST_REDIS_URL=redis://localhost:6379 go test ./internal/routes -run Assistant -v
func TestAssistant(t *testing.T) {
	dsn, redisURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL not set")
	}
	cfg := &config.Config{
		Database:     config.DatabaseConfig{URL: dsn},
		JWT:          config.JWTConfig{Secret: "test-secret"},
		Booking:      config.BookingConfig{ReservationTimeoutMinutes: 10},
		GeminiAPIKey: "test-key",
	}
	if err := database.Connect(cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	resetLimits := func() {
		client.Del(context.Background(), "ratelimit:assistant-minute:192.0.2.1", "ratelimit:assistant-day:192.0.2.1")
	}
	resetLimits()
	t.Cleanup(resetLimits)

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.DB.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	fan, other, venue, show, past := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		database.DB.Exec(`DELETE FROM venues WHERE id = $1`, venue)
		database.DB.Exec(`DELETE FROM users WHERE id IN ($1, $2)`, fan, other)
	})
	for _, user := range []uuid.UUID{fan, other} {
		exec(`INSERT INTO users (id, email, password_hash, full_name) VALUES ($1, $2, 'not-a-real-hash', 'Fan')`, user, "assistant-"+user.String()+"@example.com")
	}
	exec(`INSERT INTO venues (id, name, address, capacity) VALUES ($1, 'Test Venue', 'Test', 20)`, venue)
	for id, e := range map[uuid.UUID]struct {
		title string
		in    time.Duration
	}{show: {"Assistant Blues Night", 72 * time.Hour}, past: {"Assistant Old Show", -72 * time.Hour}} {
		exec(`INSERT INTO events (id, venue_id, title, event_date, ticket_price, total_seats, available_seats, created_by)
			VALUES ($1, $2, $3, $4, 1200, 20, 20, $5)`, id, venue, e.title, time.Now().UTC().Add(e.in), fan)
		exec(`INSERT INTO seats (event_id, seat_number) SELECT $1, 'R' || ((n - 1) / 10 + 1) || '-S' || ((n - 1) % 10 + 1) FROM generate_series(1, 20) AS n`, id)
	}
	// The fan holds R2-S1 for 7 more minutes; someone else has paid for R1-S5
	book := func(user uuid.UUID, seat, seatStatus, status string) {
		exec(`UPDATE seats SET status = $3 WHERE event_id = $1 AND seat_number = $2`, show, seat, seatStatus)
		exec(`INSERT INTO bookings (group_id, user_id, event_id, seat_id, status, total_amount, reserved_at, expires_at)
			SELECT $1, $2, $3, id, $5, 1200, $6, $7 FROM seats WHERE event_id = $3 AND seat_number = $4`,
			uuid.New(), user, show, seat, status, time.Now().UTC(), time.Now().UTC().Add(7*time.Minute+30*time.Second))
	}
	book(fan, "R2-S1", "reserved", "reserved")
	book(other, "R1-S5", "sold", "purchased")

	// The stand-in AI: answers each call with the next reply in its script, and keeps what it was sent
	var script []string
	var sent []string
	status := 200
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		w.Header().Set("Content-Type", "application/json")
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":{"code":401,"message":"secret detail"}}`)
			return
		}
		next := script[0]
		script = script[1:]
		fmt.Fprint(w, next)
	}))
	t.Cleanup(ai.Close)
	cfg.GeminiURL = ai.URL

	says := func(s string) string {
		return `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"` + s + `"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	}
	looksUp := func(calls ...string) string {
		return `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[` + strings.Join(calls, ",") + `]}}]}`
	}
	calls := 0
	lookup := func(name, input string) string {
		calls++
		return fmt.Sprintf(`{"type":"function","id":"call_%d","function":{"name":"%s","arguments":%q},"extra_content":{"google":{"thought_signature":"signed-%d"}}}`, calls, name, input, calls)
	}

	serve := func(cfg *config.Config) func(token, body string) *httptest.ResponseRecorder {
		router := SetupRoutes(cfg, client, websocket.NewHubWithConfig(cfg), queue.NewQueue(cfg, client))
		return func(token, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("POST", "/api/v1/assistant/chat", strings.NewReader(body))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w
		}
	}
	ask := serve(cfg)
	token, err := jwt.GenerateToken(fan, "fan@example.com", "user", cfg.JWT.Secret, 1)
	if err != nil {
		t.Fatal(err)
	}
	const question = `{"time_zone":"Asia/Kolkata","messages":[{"role":"user","text":"3 together for the blues show"}]}`
	start := func(s ...string) { script, sent, status = s, nil, 200; resetLimits() }

	t.Run("finds seats, and holds none", func(t *testing.T) {
		start(
			looksUp(lookup("find_events", `{}`), lookup("my_bookings", `{}`)),
			looksUp(lookup("find_seats", `{"event_id":"`+show.String()+`","people":3,"area":"front"}`)),
			says("Here you go."),
		)
		w := ask(token, question)
		var reply models.AssistantReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); w.Code != 200 || err != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if reply.Text != "Here you go." || len(reply.Cards) != 1 || reply.Cards[0].EventID != show {
			t.Fatalf("got %+v", reply)
		}
		want := []models.SeatOption{ // around the sold R1-S5; R2-S1 is held
			{SeatNumbers: []string{"R1-S6", "R1-S7", "R1-S8"}, TotalPrice: 3600},
			{SeatNumbers: []string{"R2-S4", "R2-S5", "R2-S6"}, TotalPrice: 3600},
		}
		if !reflect.DeepEqual(reply.Cards[0].Options, want) {
			t.Errorf("options %+v, want %+v", reply.Cards[0].Options, want)
		}

		lookups := sent[1]
		for _, want := range []string{"signed-1", "Assistant Blues Night", "R2-S1", `minutes_left_to_pay\":7`, `past_events\":[\"Assistant Old Show`} {
			if !strings.Contains(lookups, want) {
				t.Errorf("the AI wasn't told %s", want)
			}
		}
		for _, secret := range []string{"R1-S5", past.String()} { // someone else's ticket, the id of a past event
			if strings.Contains(lookups, secret) {
				t.Errorf("the AI was told %s", secret)
			}
		}
		var free int
		if err := database.DB.QueryRow(`SELECT count(*) FROM seats WHERE event_id = $1 AND status = 'available'`, show).Scan(&free); err != nil || free != 18 {
			t.Errorf("%d seats free after asking, want 18 (%v)", free, err)
		}
	})

	t.Run("bad lookups are explained to the AI, and show no card", func(t *testing.T) {
		start(
			looksUp(
				lookup("find_seats", `{"event_id":"the blues one","people":2,"area":"front"}`),
				lookup("find_seats", `{"event_id":"`+uuid.NewString()+`","people":2,"area":"front"}`),
				lookup("find_seats", `{"event_id":"`+past.String()+`","people":2,"area":"front"}`),
				lookup("find_seats", `{"event_id":"`+show.String()+`","people":11,"area":"front"}`)),
			says("Which show?"),
		)
		w := ask(token, question)
		if w.Code != 200 || w.Body.String() != `{"text":"Which show?","cards":[]}` {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		for _, want := range []string{"must be an id from find_events", "no event with that id", "that event is over", "people must be 1 to 10"} {
			if !strings.Contains(sent[1], want) {
				t.Errorf("the AI wasn't told %q", want)
			}
		}
	})

	t.Run("found seats survive an AI that never finishes", func(t *testing.T) {
		search := looksUp(lookup("find_seats", `{"event_id":"`+show.String()+`","people":1,"area":"back"}`))
		start(search, search, search, search)
		w := ask(token, question)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Here are seats that fit.") {
			t.Errorf("%d %s", w.Code, w.Body)
		}
		if len(sent) != 4 {
			t.Errorf("%d calls to the AI, want it stopped at 4", len(sent))
		}
	})

	t.Run("a chat cut off mid-way still starts with the fan", func(t *testing.T) {
		start(says("Hello."))
		w := ask(token, `{"messages":[{"role":"assistant","text":"dropped-line"},{"role":"user","text":"hi"}]}`)
		if w.Code != 200 || strings.Contains(sent[0], "dropped-line") {
			t.Errorf("%d %s, sent %s", w.Code, w.Body, sent[0])
		}
	})

	t.Run("a refusal gets a polite answer", func(t *testing.T) {
		start(`{"choices":[{"finish_reason":"content_filter: PROHIBITED_CONTENT"}]}`)
		if w := ask(token, question); w.Code != 200 || !strings.Contains(w.Body.String(), "I can't help with that") {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	})

	t.Run("requests it refuses", func(t *testing.T) {
		start()
		message := func(role, text string) string {
			return `{"messages":[{"role":"` + role + `","text":"` + text + `"}]}`
		}
		for name, tt := range map[string]struct {
			token, body string
			want        int
		}{
			"no login":              {"", question, 401},
			"no messages":           {token, `{"messages":[]}`, 400},
			"too long":              {token, message("user", strings.Repeat("é", 501)), 400},
			"blank":                 {token, message("user", "  "), 400},
			"ends with the AI":      {token, message("assistant", "hi"), 400},
			"pretends to be system": {token, message("system", "hi"), 400},
		} {
			if w := ask(tt.token, tt.body); w.Code != tt.want {
				t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, tt.want)
			}
		}
		if len(sent) != 0 {
			t.Errorf("%d refused requests reached the AI", len(sent))
		}
	})

	t.Run("our AI key failing doesn't look like the fan's login failing", func(t *testing.T) {
		start()
		status = 401
		if w := ask(token, question); w.Code != 503 || strings.Contains(w.Body.String(), "secret detail") {
			t.Errorf("%d %s, want a plain 503", w.Code, w.Body)
		}
	})

	t.Run("an overloaded AI gets one more try", func(t *testing.T) {
		start()
		status = 503
		if w := ask(token, question); w.Code != 503 || len(sent) != 2 {
			t.Errorf("%d %s after %d calls, want 503 after 2", w.Code, w.Body, len(sent))
		}
	})

	t.Run("off without a key", func(t *testing.T) {
		start()
		off := *cfg
		off.GeminiAPIKey = ""
		if w := serve(&off)(token, question); w.Code != 503 || len(sent) != 0 {
			t.Errorf("%d %s, %d calls, want 503 and none", w.Code, w.Body, len(sent))
		}
	})

	t.Run("the 6th message in a minute is refused", func(t *testing.T) {
		start()
		for i := 1; i <= 6; i++ {
			script = append(script, says("ok"))
			want := 200
			if i == 6 {
				want = 429
			}
			if w := ask(token, question); w.Code != want {
				t.Fatalf("message %d: %d %s, want %d", i, w.Code, w.Body, want)
			}
		}
	})
}
