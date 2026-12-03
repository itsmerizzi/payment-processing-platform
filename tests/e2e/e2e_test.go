//go:build e2e

// Package e2e drives the running compose stack over HTTP only: it creates
// payments through the API and checks the final state and the webhook the
// receiver got. `make test-e2e` brings the stack up and down around it.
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
	Type      string `json:"type"`
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func create(t *testing.T, amount int, key string) payment {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"amount": amount, "currency": "BRL", "callback_url": "http://webhook-receiver:9000/webhooks"})
	req, _ := http.NewRequest(http.MethodPost, apiURL+"/payments", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Request-Id", "e2e-"+key)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /payments = %d %s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("X-Request-Id"); got != "e2e-"+key {
		t.Fatalf("X-Request-Id = %q, want the one sent", got)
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

func TestPaymentsReachFinalStateAndNotifyTheClient(t *testing.T) {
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
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			p := create(t, tc.amount, fmt.Sprintf("e2e-%s-%d", run, tc.amount))

			eventually(t, "final status", func() string {
				var got payment
				getJSON(t, apiURL+"/payments/"+p.ID, &got)
				if got.Status != tc.status {
					return "status = " + got.Status + ", want " + tc.status
				}
				return ""
			})
			eventually(t, "webhook at the receiver", func() string {
				var evs []receivedEvent
				getJSON(t, receiverURL+"/events?payment_id="+p.ID, &evs)
				if len(evs) != 1 {
					return fmt.Sprintf("receiver has %d events, want 1", len(evs))
				}
				if evs[0].Type != tc.eventType || evs[0].Status != tc.status {
					return fmt.Sprintf("event = %+v, want %s / %s", evs[0], tc.eventType, tc.status)
				}
				return ""
			})
		})
	}
}
