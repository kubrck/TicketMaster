package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"event-ticketing-system/internal/config"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const (
	idempotencyTTL        = 24 * time.Hour
	idempotencyLockTTL    = 30 * time.Second
	idempotencyKeyPrefix  = "idempotency:"
	idempotencyLockPrefix = "idempotency:lock:"
)

type IdempotencyMiddleware struct {
	redis  *redis.Client
	config *config.Config
}

func NewIdempotencyMiddleware(redis *redis.Client, cfg *config.Config) *IdempotencyMiddleware {
	return &IdempotencyMiddleware{
		redis:  redis,
		config: cfg,
	}
}

func (m *IdempotencyMiddleware) IdempotencyKey() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost &&
			c.Request.Method != http.MethodPut &&
			c.Request.Method != http.MethodPatch {
			c.Next()
			return
		}

		idempotencyKey := c.GetHeader("Idempotency-Key")
		if idempotencyKey == "" {
			c.Next()
			return
		}

		// Scope keys to the caller: the same key from another user must never replay this user's response.
		userID, _ := c.Get("user_id")
		cacheKey := fmt.Sprintf("%s%v:%s", idempotencyKeyPrefix, userID, idempotencyKey)
		lockKey := fmt.Sprintf("%s%v:%s", idempotencyLockPrefix, userID, idempotencyKey)
		lockAcquired := false

		bodyBytes, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "unreadable body"})
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		bodyHash := fmt.Sprintf("%x", sha256.Sum256(bodyBytes))

		if m.redis != nil {
			cachedResponse, err := m.redis.Get(c.Request.Context(), cacheKey).Result()
			if err == nil {
				var response CachedResponse
				if err := json.Unmarshal([]byte(cachedResponse), &response); err == nil {
					// Replaying the first answer would tell the client its new request succeeded.
					// Responses saved before hashes were stored have none.
					if response.BodyHash != "" && response.BodyHash != bodyHash {
						c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": "idempotency key was already used with a different request"})
						return
					}
					c.Status(response.StatusCode)

					for k, v := range response.Headers {
						c.Header(k, v)
					}

					c.Writer.Write(response.Body)
					c.Abort()
					return
				}
			}

			locked, err := m.redis.SetNX(c.Request.Context(), lockKey, "1", idempotencyLockTTL).Result()
			if err == nil && !locked {
				c.JSON(http.StatusConflict, gin.H{"error": "request with this idempotency key is already in progress"})
				c.Abort()
				return
			}
			if err == nil && locked {
				lockAcquired = true
			}
		}

		responseWriter := &responseRecorder{
			ResponseWriter: c.Writer,
			body:           &bytes.Buffer{},
			statusCode:     http.StatusOK,
		}

		c.Writer = responseWriter
		c.Next()

		if m.redis == nil || !lockAcquired {
			return
		}

		releaseCtx := context.WithoutCancel(c.Request.Context())
		if responseWriter.statusCode >= 400 && responseWriter.statusCode < 500 {
			// Refused, so nothing happened: the client can fix the cause and reuse the key now.
			_ = m.redis.Del(releaseCtx, lockKey).Err()
			return
		}
		if responseWriter.statusCode < 200 || responseWriter.statusCode >= 300 {
			// Unknown outcome: keep the lock until TTL so a retry can't run a duplicate operation.
			return
		}

		cachedResponse := CachedResponse{
			StatusCode: responseWriter.statusCode,
			Headers:    make(map[string]string),
			Body:       responseWriter.body.Bytes(),
			BodyHash:   bodyHash,
		}

		for k, v := range c.Writer.Header() {
			if len(v) > 0 {
				cachedResponse.Headers[k] = v[0]
			}
		}

		data, err := json.Marshal(cachedResponse)
		if err != nil {
			return
		}

		if err := m.redis.Set(releaseCtx, cacheKey, data, idempotencyTTL).Err(); err != nil {
			return
		}

		// Release the lock only after the response is cached so retries replay the result.
		_ = m.redis.Del(releaseCtx, lockKey).Err()
	}
}

type CachedResponse struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers"`
	Body       []byte            `json:"body"`
	BodyHash   string            `json:"body_hash"` // of the request
}

type responseRecorder struct {
	gin.ResponseWriter
	body       *bytes.Buffer
	statusCode int
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

func (r *responseRecorder) WriteHeader(statusCode int) {
	r.statusCode = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}
