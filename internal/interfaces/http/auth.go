package http

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"payment-processing-platform/internal/application"
)

type principalKey struct{}

// reqInfo lets the auth step tell the outer logging middleware who made the
// request, so the access log line carries merchant_id and key_prefix.
type reqInfo struct{ merchantID, keyPrefix string }

type infoKey struct{}

func merchantID(ctx context.Context) string {
	p, _ := ctx.Value(principalKey{}).(application.Principal)
	return p.MerchantID
}

// bearerToken extracts the token of "Authorization: Bearer <token>".
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	return token, ok && strings.EqualFold(scheme, "Bearer") && token != "" && !strings.ContainsAny(token, " \t")
}

// requireAuth answers 401 unless the request carries a valid, active API key;
// otherwise it puts the merchant in the context. The key itself is never logged.
func requireAuth(auth application.Authenticator, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			unauthorized(w, "missing or malformed Authorization header, expected: Bearer <API key>")
			return
		}
		p, err := auth.Authenticate(r.Context(), token)
		if errors.Is(err, application.ErrUnauthorized) {
			unauthorized(w, "invalid or revoked API key")
			return
		}
		if err != nil {
			handleError(w, r, err)
			return
		}
		ctx := context.WithValue(r.Context(), principalKey{}, p)
		if info, ok := ctx.Value(infoKey{}).(*reqInfo); ok {
			info.merchantID, info.keyPrefix = p.MerchantID, p.KeyPrefix
		}
		ctx = context.WithValue(ctx, ctxKey{}, logger(ctx).With("merchant_id", p.MerchantID, "key_prefix", p.KeyPrefix))
		next(w, r.WithContext(ctx))
	}
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "unauthorized", msg)
}
