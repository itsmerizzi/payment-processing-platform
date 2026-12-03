package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateCallbackURL(t *testing.T) {
	tests := []struct {
		name, url string
		ok        bool
	}{
		{"empty means no webhook", "", true},
		{"http", "http://client.example/hook", true},
		{"https with port, path and query", "https://client.example:8443/a/b?x=1", true},
		{"compose service name", "http://webhook-receiver:9000/webhooks", true},
		{"ftp", "ftp://client.example/hook", false},
		{"javascript", "javascript:alert(1)", false},
		{"file", "file:///etc/passwd", false},
		{"no scheme", "client.example/hook", false},
		{"no host", "http:///hook", false},
		{"relative", "/hook", false},
		{"credentials", "https://user:pass@client.example/hook", false},
		{"garbage", "http://[::1", false},
		{"too long", "https://client.example/" + strings.Repeat("a", 2048), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCallbackURL(tt.url)
			if tt.ok && err != nil || !tt.ok && !errors.Is(err, ErrInvalidCallbackURL) {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}
