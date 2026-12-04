// Package apikey generates API keys and derives what is stored about them.
//
// A key is "ppp_sk_" + 32 random bytes in base64url (43 characters), so it has
// 256 bits of entropy. Only its SHA-256 is stored. A slow hash such as bcrypt
// protects low-entropy passwords against guessing; a key that cannot be guessed
// gains nothing from it, and a per-request bcrypt would only add latency and a
// CPU-exhaustion vector to every API call (see ADR 0007).
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

const (
	Scheme = "ppp_sk_"
	// PrefixLen is how many characters of the random part stay visible.
	PrefixLen = 8
	randBytes = 32
)

// Key is a freshly generated key: Plain is shown once and never stored.
type Key struct {
	Plain  string
	Prefix string
	Hash   string
}

func Generate() (Key, error) {
	b := make([]byte, randBytes)
	if _, err := rand.Read(b); err != nil {
		return Key{}, err
	}
	plain := Scheme + base64.RawURLEncoding.EncodeToString(b)
	return Key{Plain: plain, Prefix: Prefix(plain), Hash: Hash(plain)}, nil
}

// Hash is the hex SHA-256 of the whole key.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Prefix is the visible, loggable part: the scheme plus the first characters of
// the random part. Callers must check WellFormed first.
func Prefix(key string) string {
	return key[:len(Scheme)+PrefixLen]
}

// WellFormed reports whether s has the shape of a key, so obviously wrong
// tokens are refused before touching the database.
func WellFormed(s string) bool {
	if !strings.HasPrefix(s, Scheme) || len(s) != len(Scheme)+base64.RawURLEncoding.EncodedLen(randBytes) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(s[len(Scheme):])
	return err == nil
}

// Equal compares two hashes in constant time.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
