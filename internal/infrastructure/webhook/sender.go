package webhook

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"time"

	"payment-processing-platform/internal/application"
)

// Sender posts deliveries signed with Secret. The id is the same on every
// attempt; the timestamp (and so the signature) is fresh on each one.
type Sender struct {
	Secret string
	Client *http.Client
	Now    func() time.Time // nil uses time.Now
}

// NewSender returns a Sender whose requests give up after timeout. Redirects
// are not followed: a 3xx counts as a failure instead of sending the signed
// body to a place the client did not choose.
func NewSender(secret string, timeout time.Duration) *Sender {
	return &Sender{Secret: secret, Client: &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *Sender) Send(ctx context.Context, d application.WebhookDelivery) (int, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	ts := strconv.FormatInt(now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(d.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderID, d.ID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, Sign(s.Secret, ts, d.Payload))

	resp, err := s.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16)) // lets the connection be reused
	return resp.StatusCode, nil
}
