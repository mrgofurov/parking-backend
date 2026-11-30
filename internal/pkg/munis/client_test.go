package munis

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The relay (magnitgo-crm /v1/parking-uzqr) is just a base URL with a path
// prefix: every Munis path must land under it, and every call — QR, login and
// payment lookup — must carry the proxy secret.
func TestClientThroughRelay(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method+" "+r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/parking-uzqr/qr/generate":
			_, _ = io.WriteString(w, `{"success":true,"qr":"000201QR"}`)
		case "/v1/parking-uzqr/service/auth/token":
			_, _ = io.WriteString(w, `{"accessToken":"tok","expiresIn":36000}`)
		case "/v1/parking-uzqr/1.0.0/api/payments":
			if r.URL.Query().Get("bill_number") != "B1" {
				t.Errorf("bill_number lost: %s", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","response_body":{"bill_number":"B1","amount_value":500000,"payment_id":7}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	base := srv.URL + "/v1/parking-uzqr"
	c := NewClient(Config{
		ApiURL: base, Username: "u", Password: "p",
		QRApiURL: base, QRAuthToken: "qr-token",
		ProxySecret: "relay-secret",
	})

	qr, err := c.GenerateQR(context.Background(), 5000, "B1")
	if err != nil || qr != "000201QR" {
		t.Fatalf("GenerateQR = %q, %v", qr, err)
	}
	res, err := c.GetPayment(context.Background(), "B1")
	if err != nil || !res.Found() || res.ResponseBody.PaidSum() != 5000 {
		t.Fatalf("GetPayment = %+v, %v", res, err)
	}

	for _, k := range []string{
		"POST /v1/parking-uzqr/qr/generate",
		"POST /v1/parking-uzqr/service/auth/token",
		"GET /v1/parking-uzqr/1.0.0/api/payments",
	} {
		h, ok := seen[k]
		if !ok {
			t.Fatalf("%s never called; saw %v", k, seen)
		}
		if h.Get(ProxySecretHeader) != "relay-secret" {
			t.Errorf("%s: proxy secret missing", k)
		}
	}
	if seen["POST /v1/parking-uzqr/qr/generate"].Get("Auth-Token") != "qr-token" {
		t.Errorf("Auth-Token missing on qr/generate")
	}
	if !strings.HasPrefix(seen["GET /v1/parking-uzqr/1.0.0/api/payments"].Get("Authorization"), "Bearer tok") {
		t.Errorf("Bearer token missing on payments")
	}
}

// Talking to Munis directly (no relay) must not send the header at all.
func TestClientWithoutRelaySendsNoSecret(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get(ProxySecretHeader)
		_, _ = io.WriteString(w, `{"success":true,"qr":"x"}`)
	}))
	defer srv.Close()
	c := NewClient(Config{QRApiURL: srv.URL, QRAuthToken: "t"})
	if _, err := c.GenerateQR(context.Background(), 1000, "B2"); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("secret header sent without a relay: %q", got)
	}
}

func TestRefusedLoginShowsMunisReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"Invalid user credentials"}`))
	}))
	defer srv.Close()
	c := NewClient(Config{ApiURL: srv.URL, Username: "u", Password: "p"})
	_, err := c.GetPayment(context.Background(), "1")
	if err == nil || !errors.Is(err, ErrUnavailable) ||
		!strings.Contains(err.Error(), "status=400") || !strings.Contains(err.Error(), "Invalid user credentials") {
		t.Fatalf("err = %v", err)
	}
}

func TestPaymentNotYetPaidAs404(t *testing.T) {
	notFound := `{"code":2,"msg":"Платеж не найден","response_body":null}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/service/auth/token":
			_, _ = w.Write([]byte(`{"accessToken":"t","expiresIn":3600}`))
		case "/1.0.0/api/payments":
			if r.URL.Query().Get("bill_number") == "wrong-url" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<html>404 page not found</html>`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(notFound))
		}
	}))
	defer srv.Close()
	c := NewClient(Config{ApiURL: srv.URL, Username: "u", Password: "p"})

	res, err := c.GetPayment(context.Background(), "261201002590169")
	if err != nil || res.Found() {
		t.Fatalf("JSON 404 should be 'not paid yet': res=%+v err=%v", res, err)
	}
	if _, err := c.GetPayment(context.Background(), "wrong-url"); err == nil {
		t.Fatal("a 404 without Munis's envelope must stay an error")
	}
}
