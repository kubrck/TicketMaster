package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"event-ticketing-system/internal/config"

	"github.com/gin-gonic/gin"
)

// Requests that never reach the booking service: unsigned, badly signed, or not a paid
// booking order must not record a purchase, and only a bad signature is an error.
func TestRazorpayWebhookVerification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "webhook_secret"
	sign := func(body, key string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(body))
		return hex.EncodeToString(mac.Sum(nil))
	}
	paidWithoutBooking := `{"entity":"event","event":"order.paid","payload":{"order":{"entity":{"id":"order_1","notes":[]}}}}`
	otherEvent := `{"entity":"event","event":"payment.failed","payload":{}}`

	cases := []struct {
		name, secret, body, signature string
		want                          int
	}{
		{"webhooks not configured", "", otherEvent, sign(otherEvent, secret), http.StatusNotFound},
		{"missing signature", secret, paidWithoutBooking, "", http.StatusBadRequest},
		{"wrong secret", secret, paidWithoutBooking, sign(paidWithoutBooking, "other"), http.StatusBadRequest},
		{"tampered body", secret, strings.Replace(paidWithoutBooking, "order_1", "order_2", 1), sign(paidWithoutBooking, secret), http.StatusBadRequest},
		{"ignored event type", secret, otherEvent, sign(otherEvent, secret), http.StatusOK},
		{"order without booking notes", secret, paidWithoutBooking, sign(paidWithoutBooking, secret), http.StatusOK},
	}
	for _, c := range cases {
		h := NewBookingHandler(nil, nil, config.RazorpayConfig{WebhookSecret: c.secret})
		router := gin.New()
		router.POST("/webhooks/razorpay", h.RazorpayWebhook)
		req := httptest.NewRequest(http.MethodPost, "/webhooks/razorpay", strings.NewReader(c.body))
		if c.signature != "" {
			req.Header.Set("X-Razorpay-Signature", c.signature)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body.String())
		}
	}
}
