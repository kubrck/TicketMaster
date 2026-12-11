package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"event-ticketing-system/internal/config"
)

// fakeRazorpay serves canned order/payment replies and records the calls that move money.
type fakeRazorpay struct {
	mu       sync.Mutex
	order    string // the order's JSON
	payments string // the order's payments list JSON
	calls    []string
}

func (f *fakeRazorpay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if user, pass, ok := r.BasicAuth(); !ok || user != "rzp_test_key" || pass != "secret" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"BAD_REQUEST_ERROR","description":"Authentication failed"}}`))
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /orders/order_1":
		_, _ = w.Write([]byte(f.order))
	case "GET /orders/order_1/payments":
		_, _ = w.Write([]byte(f.payments))
	default:
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{}`))
	}
}

func newTestPaymentService(t *testing.T, f *fakeRazorpay, secret string) *PaymentService {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := NewPaymentService(&config.Config{Razorpay: config.RazorpayConfig{KeyID: "rzp_test_key", KeySecret: secret, Currency: "INR"}})
	s.baseURL = srv.URL
	return s
}

func TestRazorpayGetPayment(t *testing.T) {
	ctx := context.Background()

	paid := &fakeRazorpay{order: `{"id":"order_1","status":"paid","amount":49900,"currency":"INR"}`}
	if got, err := newTestPaymentService(t, paid, "secret").GetPayment(ctx, "order_1"); err != nil || got.Status != PaymentSucceeded {
		t.Errorf("paid order: got %+v, %v", got, err)
	}

	unpaid := &fakeRazorpay{order: `{"id":"order_1","status":"created","amount":49900,"currency":"INR"}`}
	if got, err := newTestPaymentService(t, unpaid, "secret").GetPayment(ctx, "order_1"); err != nil || got.Status != PaymentPending {
		t.Errorf("unpaid order: got %+v, %v", got, err)
	}

	// Authorized but not captured (manual capture): captured, then reported as paid.
	authorized := &fakeRazorpay{
		order:    `{"id":"order_1","status":"attempted","amount":49900,"currency":"INR"}`,
		payments: `{"items":[{"id":"pay_failed","status":"failed","amount":49900},{"id":"pay_1","status":"authorized","amount":49900,"currency":"INR"}]}`,
	}
	got, err := newTestPaymentService(t, authorized, "secret").GetPayment(ctx, "order_1")
	if err != nil || got.Status != PaymentSucceeded {
		t.Errorf("authorized payment: got %+v, %v", got, err)
	}
	if len(authorized.calls) != 1 || authorized.calls[0] != "POST /payments/pay_1/capture" {
		t.Errorf("authorized payment: calls %v, want one capture of pay_1", authorized.calls)
	}

	// API errors surface as ErrPaymentFailed (temporary: the purchase is retried).
	if _, err := newTestPaymentService(t, paid, "wrong").GetPayment(ctx, "order_1"); !errors.Is(err, ErrPaymentFailed) {
		t.Errorf("bad credentials: got %v, want ErrPaymentFailed", err)
	}
}

// A refund is issued once per captured payment; repeating it (a retried webhook) is a no-op.
func TestRazorpayRefundPayment(t *testing.T) {
	f := &fakeRazorpay{payments: `{"items":[
		{"id":"pay_failed","status":"failed","amount":49900},
		{"id":"pay_done","status":"refunded","amount":49900,"amount_refunded":49900},
		{"id":"pay_1","status":"captured","amount":49900,"amount_refunded":0}]}`}
	if err := newTestPaymentService(t, f, "secret").RefundPayment(context.Background(), "order_1"); err != nil {
		t.Fatalf("refund: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != "POST /payments/pay_1/refund" {
		t.Errorf("calls %v, want one refund of pay_1", f.calls)
	}
}

func TestSimulatedPaymentsWithoutKeys(t *testing.T) {
	s := NewPaymentService(&config.Config{})
	if s.IsEnabled() {
		t.Fatal("no keys: want simulated payments")
	}
	if got, err := s.GetPayment(context.Background(), "sim_1"); err != nil || got.Status != PaymentSucceeded {
		t.Errorf("simulated: got %+v, %v", got, err)
	}
}
