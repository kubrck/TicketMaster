package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Run: TEST_REDIS_URL=redis://localhost:6379 go test ./internal/middleware -run Idempotency -v
func TestIdempotencyKey(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	runs, status := 0, http.StatusOK
	router := gin.New()
	router.POST("/", NewIdempotencyMiddleware(redis.NewClient(opts), nil).IdempotencyKey(), func(c *gin.Context) {
		runs++
		c.JSON(status, gin.H{"run": runs})
	})
	send := func(key, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	key := uuid.NewString()
	_, first := send(key, "a")
	if code, again := send(key, "a"); code != 200 || again != first || runs != 1 {
		t.Errorf("same request: %d %s after %d runs, want a replay of %s", code, again, runs, first)
	}
	if code, _ := send(key, "b"); code != http.StatusUnprocessableEntity || runs != 1 {
		t.Errorf("same key, different body: %d after %d runs, want 422 and no run", code, runs)
	}

	key, status = uuid.NewString(), http.StatusPaymentRequired
	send(key, "a")
	status = http.StatusOK
	if code, _ := send(key, "a"); code != 200 {
		t.Errorf("retry after a 402: %d, want 200", code)
	}

	key, status = uuid.NewString(), http.StatusInternalServerError
	send(key, "a")
	if code, _ := send(key, "a"); code != http.StatusConflict {
		t.Errorf("retry right after a 500: %d, want 409 (outcome unknown)", code)
	}
}
