package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"payment-processing-platform/internal/application"
	"payment-processing-platform/internal/application/fakes"
	apihttp "payment-processing-platform/internal/interfaces/http"
)

// fakeAuth knows two active keys and one revoked.
type fakeAuth struct{}

func (fakeAuth) Authenticate(_ context.Context, key string) (application.Principal, error) {
	switch key {
	case "key-a":
		return application.Principal{MerchantID: "a", KeyPrefix: "ppp_sk_aaaa"}, nil
	case "key-b":
		return application.Principal{MerchantID: "b", KeyPrefix: "ppp_sk_bbbb"}, nil
	case "key-boom":
		return application.Principal{}, errors.New("db down")
	}
	return application.Principal{}, application.ErrUnauthorized // unknown or revoked
}

func TestPaymentsRequireAPIKey(t *testing.T) {
	h := newServer()
	body := `{"amount": 1000, "currency": "BRL"}`
	for name, authz := range map[string]string{
		"no header":      "",
		"wrong scheme":   "Basic key-a",
		"no token":       "Bearer ",
		"token only":     "key-a",
		"two tokens":     "Bearer key-a key-b",
		"unknown key":    "Bearer nope",
		"revoked key":    "Bearer key-revoked",
		"empty bearer":   "Bearer",
		"lowercase name": "bearer nope",
	} {
		for _, route := range []struct{ method, path string }{{"POST", "/payments"}, {"GET", "/payments/0190a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b"}} {
			rec := doAs(h, authz, route.method, route.path, "k", body)
			if rec.Code != 401 || !strings.Contains(rec.Body.String(), `"code":"unauthorized"`) || rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%s %s %s: %d %s", name, route.method, route.path, rec.Code, rec.Body)
			}
		}
	}

	if rec := doAs(h, "bearer key-a", "POST", "/payments", "k", body); rec.Code != 201 {
		t.Fatalf("valid key (scheme in lower case) = %d %s", rec.Code, rec.Body)
	}
	if rec := doAs(h, "Bearer key-boom", "POST", "/payments", "k", body); rec.Code != 500 {
		t.Fatalf("authenticator failure = %d, want 500", rec.Code)
	}
}

func TestProbesNeedNoAPIKey(t *testing.T) {
	h := newServer()
	for _, p := range []string{"/healthz", "/readyz"} {
		if rec := doAs(h, "", "GET", p, "", ""); rec.Code != 200 {
			t.Errorf("%s = %d", p, rec.Code)
		}
	}
}

func TestMerchantIsolationOverHTTP(t *testing.T) {
	repo := fakes.NewRepo()
	h := apihttp.NewHandler(application.NewCreatePayment(repo, &seqUUIDs{}, fakes.FixedClock{}), application.NewGetPayment(repo), fakeAuth{})
	body := `{"amount": 1000, "currency": "BRL"}`
	a := doAs(h, "Bearer key-a", "POST", "/payments", "same", body)
	b := doAs(h, "Bearer key-b", "POST", "/payments", "same", body)
	if a.Code != 201 || b.Code != 201 {
		t.Fatalf("same Idempotency-Key in two merchants: %d / %d", a.Code, b.Code)
	}
	var pa, pb struct{ ID string }
	_ = json.Unmarshal(a.Body.Bytes(), &pa)
	_ = json.Unmarshal(b.Body.Bytes(), &pb)
	if pa.ID == pb.ID {
		t.Fatal("two merchants got the same payment")
	}
	if rec := doAs(h, "Bearer key-b", "GET", "/payments/"+pa.ID, "", ""); rec.Code != 404 {
		t.Fatalf("other merchant's payment = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := doAs(h, "Bearer key-a", "GET", "/payments/"+pa.ID, "", ""); rec.Code != 200 {
		t.Fatalf("own payment = %d", rec.Code)
	}
}

func TestLogsCarryMerchantAndPrefixButNeverTheKey(t *testing.T) {
	repo := fakes.NewRepo()
	logs := &bytes.Buffer{}
	api := apihttp.NewHandler(application.NewCreatePayment(repo, &fakes.SeqIDs{}, fakes.FixedClock{}), application.NewGetPayment(repo), fakeAuth{})
	h := apihttp.Middleware(api, slog.New(slog.NewJSONHandler(logs, nil)), nil)

	req := httptest.NewRequest("POST", "/payments", strings.NewReader(`{"amount": 1000, "currency": "BRL"}`))
	req.Header.Set("Authorization", "Bearer key-a")
	req.Header.Set("Idempotency-Key", "k")
	h.ServeHTTP(httptest.NewRecorder(), req)

	out := logs.String()
	if !strings.Contains(out, `"merchant_id":"a"`) || !strings.Contains(out, `"key_prefix":"ppp_sk_aaaa"`) {
		t.Fatalf("log lacks merchant_id/key_prefix: %s", out)
	}
	if strings.Contains(out, "key-a") {
		t.Fatalf("log contains the key: %s", out)
	}
	if strings.Count(out, `"merchant_id":"a"`) != 2 { // "payment created" + the request line
		t.Fatalf("expected merchant_id in every line: %s", out)
	}
}

// seqUUIDs returns distinct UUID-shaped ids, which GET /payments/{id} requires.
type seqUUIDs struct{ n int }

func (s *seqUUIDs) NewID() (string, error) {
	s.n++
	return fmt.Sprintf("0190a1b2-c3d4-7e5f-8a6b-%012d", s.n), nil
}
