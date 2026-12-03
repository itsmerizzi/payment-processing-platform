package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"payment-processing-platform/internal/application"
)

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestSignKnownVector(t *testing.T) {
	// printf '1767268800.{}' | openssl dgst -sha256 -hmac secret
	const want = "v1=749c0398f327aa9439449258320a5b0b40eb6e9a9a811060256a40212ab46c0f"
	if got := Sign("secret", "1767268800", []byte("{}")); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestVerify(t *testing.T) {
	body := []byte(`{"id":"e1"}`)
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := Sign("secret", ts, body)

	tests := []struct {
		name      string
		secret    string
		ts, sig   string
		body      []byte
		at        time.Time
		want      error
		tolerance time.Duration
	}{
		{"valid", "secret", ts, sig, body, now, nil, time.Minute},
		{"valid inside tolerance", "secret", ts, sig, body, now.Add(59 * time.Second), nil, time.Minute},
		{"wrong secret", "other", ts, sig, body, now, ErrBadSignature, time.Minute},
		{"tampered body", "secret", ts, sig, []byte(`{"id":"e2"}`), now, ErrBadSignature, time.Minute},
		{"timestamp swapped", "secret", strconv.FormatInt(now.Unix()+1, 10), sig, body, now, ErrBadSignature, time.Minute},
		{"missing prefix", "secret", ts, sig[3:], body, now, ErrBadSignature, time.Minute},
		{"empty signature", "secret", ts, "", body, now, ErrBadSignature, time.Minute},
		{"bad timestamp", "secret", "yesterday", sig, body, now, ErrBadSignature, time.Minute},
		{"replay too old", "secret", ts, sig, body, now.Add(2 * time.Minute), ErrStale, time.Minute},
		{"timestamp in the future", "secret", ts, sig, body, now.Add(-2 * time.Minute), ErrStale, time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Verify(tt.secret, tt.ts, tt.sig, tt.body, tt.at, tt.tolerance); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSenderSignsAndKeepsEventID(t *testing.T) {
	var gotID, gotTS, gotSig, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotTS, gotSig = r.Header.Get(HeaderID), r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderSignature)
		b := make([]byte, 100)
		n, _ := r.Body.Read(b)
		gotBody = string(b[:n])
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	s := NewSender("secret", time.Second)
	s.Now = func() time.Time { return now }
	d := application.WebhookDelivery{ID: "evt-1", URL: srv.URL, Payload: []byte(`{"a":1}`)}
	status, err := s.Send(context.Background(), d)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if gotID != "evt-1" || gotBody != `{"a":1}` {
		t.Fatalf("id=%q body=%q", gotID, gotBody)
	}
	if err := Verify("secret", gotTS, gotSig, []byte(gotBody), now, time.Minute); err != nil {
		t.Fatalf("receiver cannot verify what the sender signed: %v", err)
	}
}

func TestSenderDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect target was called")
	}))
	defer target.Close()
	srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer srv.Close()

	status, err := NewSender("s", time.Second).Send(context.Background(), application.WebhookDelivery{URL: srv.URL, Payload: []byte("{}")})
	if err != nil || status != http.StatusFound {
		t.Fatalf("status=%d err=%v", status, err)
	}
}

func TestSenderTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)

	if _, err := NewSender("s", 50*time.Millisecond).Send(context.Background(), application.WebhookDelivery{URL: srv.URL, Payload: []byte("{}")}); err == nil {
		t.Fatal("want a timeout error")
	}
}
