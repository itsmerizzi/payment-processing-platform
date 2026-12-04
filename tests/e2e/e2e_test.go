//go:build e2e

// Package e2e drives the running compose stack over HTTP only: two merchants
// create payments through the API and the test checks the final state and the
// webhook the receiver got, signed with the secret of the right merchant.
// `make test-e2e` brings the stack up and down around it and creates the merchants.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

var (
	apiURL      = env("API_URL", "http://localhost:8080")
	receiverURL = env("RECEIVER_URL", "http://localhost:9000")
	client      = &http.Client{Timeout: 5 * time.Second}
	// One API key per merchant, created by `make test-e2e`. The receiver trusts
	// e2e-secret-a / e2e-secret-b and labels each verified event "a" / "b".
	keys = map[string]string{"a": os.Getenv("API_KEY_A"), "b": os.Getenv("API_KEY_B")}
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type payment struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type receivedEvent struct {
	ID        string `json:"id"`
	Merchant  string `json:"merchant"`
	Type      string `json:"type"`
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
}

// call sends a request with the given Authorization header value (empty: none).
func call(t *testing.T, authorization, method, url string, body []byte, idemKey string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
		req.Header.Set("X-Request-Id", "e2e-"+idemKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func bearer(merchant string) string { return "Bearer " + keys[merchant] }

func getPayment(t *testing.T, merchant, id string) (int, payment) {
	t.Helper()
	code, raw := call(t, bearer(merchant), http.MethodGet, apiURL+"/payments/"+id, nil, "")
	var p payment
	_ = json.Unmarshal(raw, &p)
	return code, p
}

func getEvents(t *testing.T, paymentID string) []receivedEvent {
	t.Helper()
	resp, err := client.Get(receiverURL + "/events?payment_id=" + paymentID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var evs []receivedEvent
	if err := json.NewDecoder(resp.Body).Decode(&evs); err != nil {
		t.Fatal(err)
	}
	return evs
}

func create(t *testing.T, merchant string, amount int, key string) payment {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"amount": amount, "currency": "BRL", "callback_url": "http://webhook-receiver:9000/webhooks"})
	code, raw := call(t, bearer(merchant), http.MethodPost, apiURL+"/payments", body, key)
	if code != http.StatusCreated {
		t.Fatalf("POST /payments = %d %s", code, raw)
	}
	var p payment
	if err := json.Unmarshal(raw, &p); err != nil || p.Status != "PENDING" {
		t.Fatalf("created = %s (err %v), want PENDING", raw, err)
	}
	return p
}

// eventually polls f until it returns "" (done) or the time runs out.
func eventually(t *testing.T, what string, f func() string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		if last = f(); last == "" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s: %s", what, last)
}

func TestAPIRequiresAKey(t *testing.T) {
	body := []byte(`{"amount": 1000, "currency": "BRL"}`)
	for name, authz := range map[string]string{"no key": "", "unknown key": "Bearer ppp_sk_" + fmt.Sprintf("%043d", 0)} {
		if code, raw := call(t, authz, http.MethodPost, apiURL+"/payments", body, "k"); code != http.StatusUnauthorized {
			t.Errorf("%s: POST = %d %s, want 401", name, code, raw)
		}
	}
	resp, err := client.Get(apiURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("/healthz must stay open, got %d", resp.StatusCode)
	}
}

func TestTwoMerchantsAreIsolatedAndEachGetsItsOwnWebhook(t *testing.T) {
	if keys["a"] == "" || keys["b"] == "" {
		t.Fatal("API_KEY_A and API_KEY_B are required (make test-e2e creates them)")
	}
	// The cents pick the simulated provider's answer (see README): 00 approves,
	// 51 declines and 52 fails every attempt until the worker gives up.
	cases := []struct {
		amount            int
		status, eventType string
	}{
		{1000, "APPROVED", "payment.approved"},
		{1051, "DECLINED", "payment.declined"},
		{1052, "FAILED", "payment.failed"},
	}
	run := fmt.Sprint(time.Now().UnixNano())
	for _, merchant := range []string{"a", "b"} {
		for _, tc := range cases {
			t.Run(merchant+"/"+tc.status, func(t *testing.T) {
				t.Parallel()
				// The same Idempotency-Key for both merchants: it is scoped by merchant.
				p := create(t, merchant, tc.amount, fmt.Sprintf("e2e-%s-%d", run, tc.amount))

				eventually(t, "final status", func() string {
					if _, got := getPayment(t, merchant, p.ID); got.Status != tc.status {
						return "status = " + got.Status + ", want " + tc.status
					}
					return ""
				})
				eventually(t, "webhook at the receiver", func() string {
					evs := getEvents(t, p.ID)
					if len(evs) != 1 {
						return fmt.Sprintf("receiver has %d events, want 1", len(evs))
					}
					// Merchant is the receiver's label of the secret that verified
					// the signature: it must be this merchant's, not the other's.
					if evs[0].Type != tc.eventType || evs[0].Status != tc.status || evs[0].Merchant != merchant {
						return fmt.Sprintf("event = %+v, want %s / %s signed for merchant %s", evs[0], tc.eventType, tc.status, merchant)
					}
					return ""
				})

				other := map[string]string{"a": "b", "b": "a"}[merchant]
				if code, _ := getPayment(t, other, p.ID); code != http.StatusNotFound {
					t.Errorf("other merchant reads the payment: %d, want 404", code)
				}
			})
		}
	}
}
