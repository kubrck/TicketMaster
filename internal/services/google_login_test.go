package services

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"event-ticketing-system/internal/config"
	"event-ticketing-system/internal/database"
	"event-ticketing-system/internal/models"
	"event-ticketing-system/internal/repository"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const testClientID = "test-client.apps.googleusercontent.com"

// fakeGoogle serves a certificate like www.googleapis.com/oauth2/v1/certs and signs ID tokens with its key.
type fakeGoogle struct {
	key *rsa.PrivateKey
	srv *httptest.Server
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certs := map[string]string{"kid1": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(certs) }))
	t.Cleanup(srv.Close)
	return &fakeGoogle{key: key, srv: srv}
}

func (g *fakeGoogle) verifier() *GoogleVerifier {
	v := NewGoogleVerifier(testClientID)
	v.certsURL = g.srv.URL
	return v
}

// token returns a valid ID token for sub/email; edit tweaks the claims before signing.
func (g *fakeGoogle) token(t *testing.T, sub, email string, edit func(*GoogleClaims, *jwt.Token)) string {
	t.Helper()
	c := &GoogleClaims{Email: email, EmailVerified: true, Name: "Test User", RegisteredClaims: jwt.RegisteredClaims{
		Issuer: "https://accounts.google.com", Subject: sub, Audience: jwt.ClaimStrings{testClientID},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)), IssuedAt: jwt.NewNumericDate(time.Now()),
	}}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "kid1"
	if edit != nil {
		edit(c, tok)
	}
	s, err := tok.SignedString(g.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestGoogleVerifier(t *testing.T) {
	g := newFakeGoogle(t)
	v := g.verifier()
	ctx := context.Background()

	if c, err := v.Verify(ctx, g.token(t, "sub1", "a@example.com", nil)); err != nil || c.Subject != "sub1" || !c.EmailVerified {
		t.Fatalf("valid token: %+v, %v", c, err)
	}

	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "https://accounts.google.com", "aud": testClientID, "sub": "x", "email": "a@example.com", "exp": time.Now().Add(time.Hour).Unix()}).SignedString(other)

	bad := map[string]string{
		"wrong audience": g.token(t, "sub1", "a@example.com", func(c *GoogleClaims, _ *jwt.Token) { c.Audience = jwt.ClaimStrings{"someone-else"} }),
		"wrong issuer":   g.token(t, "sub1", "a@example.com", func(c *GoogleClaims, _ *jwt.Token) { c.Issuer = "https://evil.example.com" }),
		"expired":        g.token(t, "sub1", "a@example.com", func(c *GoogleClaims, _ *jwt.Token) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute)) }),
		"unknown key":    g.token(t, "sub1", "a@example.com", func(_ *GoogleClaims, tok *jwt.Token) { tok.Header["kid"] = "nope" }),
		"no subject":     g.token(t, "", "a@example.com", nil),
		"forged":         forged,
		"garbage":        "not.a.token",
	}
	for name, tok := range bad {
		if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalidGoogleToken) {
			t.Errorf("%s: err = %v, want ErrInvalidGoogleToken", name, err)
		}
	}
}

// TestGoogleLogin covers creating, re-using and linking accounts.
// Run: TEST_DATABASE_URL=postgres://... go test ./internal/services -run GoogleLogin -v
func TestGoogleLogin(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := database.Connect(&config.Config{Database: config.DatabaseConfig{URL: dsn}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	g := newFakeGoogle(t)
	cfg := &config.Config{JWT: config.JWTConfig{Secret: "test-secret", ExpiryHours: 1}, GoogleClientID: testClientID}
	svc := NewAuthService(repository.NewUserRepository(), cfg)
	svc.google = g.verifier()
	ctx := context.Background()

	run := uuid.NewString()[:8]
	newEmail, pwEmail := "g-new-"+run+"@example.com", "g-pw-"+run+"@example.com"
	t.Cleanup(func() { _, _ = database.DB.Exec(`DELETE FROM users WHERE email IN ($1, $2)`, newEmail, pwEmail) })

	// New Google user: account created without a usable password.
	first, err := svc.GoogleLogin(ctx, g.token(t, "sub-new-"+run, newEmail, nil))
	if err != nil || first.Token == "" || first.User.Role != models.RoleUser {
		t.Fatalf("create: %+v, %v", first, err)
	}
	if _, err := svc.Login(ctx, &models.LoginRequest{Email: newEmail, Password: ""}); !errors.Is(err, ErrInvalidCreds) {
		t.Errorf("password login to Google-only account: err = %v, want ErrInvalidCreds", err)
	}
	// Same Google account again, even after its email changed: same user.
	again, err := svc.GoogleLogin(ctx, g.token(t, "sub-new-"+run, "changed-"+newEmail, nil))
	if err != nil || again.User.ID != first.User.ID {
		t.Fatalf("repeat: %+v, %v", again, err)
	}

	// Existing password account: an unverified Google email must not take it over...
	pw, err := svc.Register(ctx, &models.RegisterRequest{Email: pwEmail, Password: "long-password-1", FullName: "PW User"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	unverified := g.token(t, "sub-pw-"+run, pwEmail, func(c *GoogleClaims, _ *jwt.Token) { c.EmailVerified = false })
	if _, err := svc.GoogleLogin(ctx, unverified); !errors.Is(err, ErrGoogleEmailUnverified) {
		t.Fatalf("unverified: err = %v, want ErrGoogleEmailUnverified", err)
	}
	// ...nor can a verified non-Gmail address Google doesn't vouch for (no hd: it may have changed hands)...
	if _, err := svc.GoogleLogin(ctx, g.token(t, "sub-pw-"+run, pwEmail, nil)); !errors.Is(err, ErrGoogleCannotLink) {
		t.Fatalf("non-authoritative email: err = %v, want ErrGoogleCannotLink", err)
	}
	// ...a Workspace account (hd set) links it, and the password keeps working.
	workspace := func(c *GoogleClaims, _ *jwt.Token) { c.HostedDomain = "example.com" }
	linked, err := svc.GoogleLogin(ctx, g.token(t, "sub-pw-"+run, pwEmail, workspace))
	if err != nil || linked.User.ID != pw.User.ID {
		t.Fatalf("link: %+v, %v", linked, err)
	}
	if _, err := svc.Login(ctx, &models.LoginRequest{Email: pwEmail, Password: "long-password-1"}); err != nil {
		t.Errorf("password login after linking: %v", err)
	}
	// A different Google account with that email can't take over the linked account.
	if _, err := svc.GoogleLogin(ctx, g.token(t, "sub-other-"+run, pwEmail, workspace)); !errors.Is(err, repository.ErrOtherGoogleAccount) {
		t.Errorf("other google account: err = %v, want ErrOtherGoogleAccount", err)
	}

	// Without a client ID, Google sign-in is off.
	if _, err := NewAuthService(repository.NewUserRepository(), &config.Config{}).GoogleLogin(ctx, "x"); !errors.Is(err, ErrGoogleDisabled) {
		t.Errorf("disabled: err = %v, want ErrGoogleDisabled", err)
	}
}
