package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestKafkaSecurity(t *testing.T) {
	dialer, transport, err := kafkaSecurity("", "", "", false, "")
	if err != nil || dialer.SASLMechanism != nil || dialer.TLS != nil || transport.SASL != nil || transport.TLS != nil {
		t.Fatalf("plaintext: want no SASL/TLS, got %+v %v", dialer, err)
	}

	dialer, transport, err = kafkaSecurity("SCRAM-SHA-512", "avnadmin", "secret", true, "")
	if err != nil || dialer.SASLMechanism.Name() != "SCRAM-SHA-512" || transport.TLS == nil {
		t.Fatalf("scram: got %+v %v", dialer, err)
	}

	if _, _, err := kafkaSecurity("gssapi", "u", "p", true, ""); err == nil {
		t.Fatal("unknown mechanism: want error")
	}
	if _, _, err := kafkaSecurity("plain", "u", "p", true, "not a cert"); err == nil {
		t.Fatal("bad CA: want error")
	}

	// A CA pasted into an env var with literal \n instead of newlines still loads.
	escaped := strings.ReplaceAll(testCAPEM(t), "\n", `\n`)
	dialer, _, err = kafkaSecurity("plain", "u", "p", false, escaped)
	if err != nil || dialer.TLS == nil || dialer.TLS.RootCAs == nil {
		t.Fatalf("escaped CA: got %v", err)
	}
}

func testCAPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
