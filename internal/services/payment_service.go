package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/models"
)

// Sentinel errors for payment operations.
var (
	ErrPaymentFailed        = errors.New("payment processing failed")
	ErrRefundFailed         = errors.New("refund processing failed")
	ErrPaymentIntentMissing = errors.New("payment has not been started for this booking")
	ErrPaymentNotCompleted  = errors.New("payment has not been completed")
	// ErrPaidAfterExpiry: the payment went through after the hold ran out and the seat went
	// to someone else, so it was refunded.
	ErrPaidAfterExpiry = errors.New("the seat hold expired before payment completed; the payment was refunded")
)

// Payment statuses, independent of the provider's own vocabulary.
const (
	PaymentSucceeded = "succeeded"
	PaymentPending   = "pending"
	PaymentRefunded  = "refunded"
)

// PaymentResult describes a booking's payment. PaymentID is the Razorpay order ID, which the
// browser's checkout pays; it is stored in the booking's payment_intent_id column.
type PaymentResult struct {
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
	Amount    int64  `json:"amount"` // in the currency's smallest unit (paise)
	Currency  string `json:"currency"`
}

// PaymentService talks to Razorpay. The browser pays an order in Razorpay's checkout; the
// server only creates orders, checks whether they were paid, and refunds. Without API keys
// every payment is simulated as successful.
type PaymentService struct {
	config  config.RazorpayConfig
	baseURL string
	client  *http.Client
}

// NewPaymentService creates a new PaymentService instance.
func NewPaymentService(cfg *config.Config) *PaymentService {
	return &PaymentService{
		config:  cfg.Razorpay,
		baseURL: "https://api.razorpay.com/v1",
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// IsEnabled returns whether real payments are configured.
func (s *PaymentService) IsEnabled() bool {
	return s != nil && s.config.IsConfigured()
}

// PreparePaymentIntent creates one Razorpay order for all bookings of a group. Razorpay has no idempotency
// keys, so a retry may create a second order; only the first one stored is ever shown to the
// customer (SetPaymentIntentID keeps an existing ID), and an unpaid order costs nothing.
func (s *PaymentService) PreparePaymentIntent(ctx context.Context, group []*models.Booking) (*PaymentResult, error) {
	booking := group[0]
	var amount int64
	for _, b := range group {
		amount += toCents(b.TotalAmount)
	}
	if !s.IsEnabled() {
		return &PaymentResult{PaymentID: fmt.Sprintf("sim_%s", booking.ID), Status: PaymentSucceeded, Amount: amount, Currency: "INR"}, nil
	}
	var order razorpayOrder
	err := s.call(ctx, http.MethodPost, "/orders", map[string]interface{}{
		"amount":   amount,
		"currency": s.config.Currency,
		"receipt":  booking.ID.String(),
		"notes": map[string]string{
			"booking_id": booking.ID.String(),
			"user_id":    booking.UserID.String(),
			"event_id":   booking.EventID.String(),
			"tickets":    strconv.Itoa(len(group)),
		},
	}, &order)
	if err != nil {
		return nil, fmt.Errorf("%w: create order: %v", ErrPaymentFailed, err)
	}
	return order.result(), nil
}

// GetPayment reports whether the order has been paid. A payment that was only authorized
// (accounts set to capture manually) is captured here, so authorized money is never left
// hanging.
func (s *PaymentService) GetPayment(ctx context.Context, orderID string) (*PaymentResult, error) {
	if !s.IsEnabled() {
		return &PaymentResult{PaymentID: orderID, Status: PaymentSucceeded}, nil
	}
	var order razorpayOrder
	if err := s.call(ctx, http.MethodGet, "/orders/"+orderID, nil, &order); err != nil {
		return nil, fmt.Errorf("%w: get order: %v", ErrPaymentFailed, err)
	}
	if order.Status == "paid" {
		// Razorpay keeps an order "paid" after its payment is refunded, so check that the money is
		// still here; otherwise a refunded customer could claim the seats once they are free again.
		payments, err := s.orderPayments(ctx, orderID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPaymentFailed, err)
		}
		result := order.result()
		result.Status = PaymentRefunded
		for _, p := range payments {
			if p.Status == "captured" && p.AmountRefunded < p.Amount {
				result.Status = PaymentSucceeded
			}
		}
		return result, nil
	}
	if order.Status == "attempted" {
		payments, err := s.orderPayments(ctx, orderID)
		if err != nil {
			return nil, err
		}
		for _, p := range payments {
			if p.Status == "authorized" {
				if err := s.call(ctx, http.MethodPost, "/payments/"+p.ID+"/capture",
					map[string]interface{}{"amount": p.Amount, "currency": p.Currency}, nil); err != nil {
					return nil, fmt.Errorf("%w: capture payment: %v", ErrPaymentFailed, err)
				}
				order.Status = "paid"
			}
		}
	}
	return order.result(), nil
}

// RefundPayment refunds every captured payment of the order in full. Safe to repeat: payments
// already refunded are skipped, so a retried webhook refunds once.
func (s *PaymentService) RefundPayment(ctx context.Context, orderID string) error {
	if !s.IsEnabled() {
		return nil
	}
	payments, err := s.orderPayments(ctx, orderID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRefundFailed, err)
	}
	for _, p := range payments {
		if p.Status != "captured" || p.AmountRefunded >= p.Amount {
			continue // authorized-only payments are voided by Razorpay without a refund
		}
		if err := s.call(ctx, http.MethodPost, "/payments/"+p.ID+"/refund", map[string]interface{}{}, nil); err != nil {
			return fmt.Errorf("%w: %v", ErrRefundFailed, err)
		}
	}
	return nil
}

type razorpayOrder struct {
	ID       string `json:"id"`
	Status   string `json:"status"` // created, attempted, paid
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

func (o razorpayOrder) result() *PaymentResult {
	status := PaymentPending
	if o.Status == "paid" {
		status = PaymentSucceeded
	}
	return &PaymentResult{PaymentID: o.ID, Status: status, Amount: o.Amount, Currency: o.Currency}
}

type razorpayPayment struct {
	ID             string `json:"id"`
	Status         string `json:"status"` // created, authorized, captured, refunded, failed
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	Currency       string `json:"currency"`
}

func (s *PaymentService) orderPayments(ctx context.Context, orderID string) ([]razorpayPayment, error) {
	var list struct {
		Items []razorpayPayment `json:"items"`
	}
	if err := s.call(ctx, http.MethodGet, "/orders/"+orderID+"/payments", nil, &list); err != nil {
		return nil, fmt.Errorf("list order payments: %w", err)
	}
	return list.Items, nil
}

// call sends one authenticated request to the Razorpay API and decodes the JSON reply.
func (s *PaymentService) call(ctx context.Context, method, path string, body, out interface{}) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.config.KeyID, s.config.KeySecret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var apiErr struct {
			Error struct {
				Code        string `json:"code"`
				Description string `json:"description"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &apiErr)
		return fmt.Errorf("razorpay %s %s: %d %s: %s", method, path, resp.StatusCode, apiErr.Error.Code, apiErr.Error.Description)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// toCents converts to the smallest currency unit, rounding instead of truncating:
// int64(19.99*100) is 1998.
func toCents(amount float64) int64 {
	return int64(math.Round(amount * 100))
}
