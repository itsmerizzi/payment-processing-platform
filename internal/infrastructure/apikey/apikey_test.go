package apikey

import (
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	a, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Generate()
	if a.Plain == b.Plain || a.Hash == b.Hash {
		t.Fatal("two keys must differ")
	}
	if !WellFormed(a.Plain) || !strings.HasPrefix(a.Plain, Scheme) {
		t.Fatalf("generated key %q is not well formed", a.Plain)
	}
	if a.Prefix != a.Plain[:len(Scheme)+PrefixLen] || strings.Contains(a.Hash, a.Plain) || len(a.Hash) != 64 {
		t.Fatalf("prefix=%q hash=%q", a.Prefix, a.Hash)
	}
	if a.Hash != Hash(a.Plain) || !Equal(a.Hash, Hash(a.Plain)) || Equal(a.Hash, b.Hash) {
		t.Fatal("hash/compare mismatch")
	}
}

func TestHashKnownVector(t *testing.T) {
	// printf abc | sha256sum
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash("abc"); got != want {
		t.Fatalf("got %s", got)
	}
}

func TestWellFormed(t *testing.T) {
	good, _ := Generate()
	for name, tc := range map[string]struct {
		in   string
		want bool
	}{
		"valid":         {good.Plain, true},
		"empty":         {"", false},
		"wrong scheme":  {"sk_" + good.Plain[len(Scheme):], false},
		"too short":     {good.Plain[:20], false},
		"too long":      {good.Plain + "a", false},
		"bad character": {good.Plain[:len(good.Plain)-1] + "!", false},
	} {
		if got := WellFormed(tc.in); got != tc.want {
			t.Errorf("%s: WellFormed = %v, want %v", name, got, tc.want)
		}
	}
}
