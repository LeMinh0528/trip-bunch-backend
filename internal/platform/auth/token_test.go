package auth

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/google/uuid"

	"tripbunch/backend/internal/platform/config"
)

func key(kid string, seed byte) config.SigningKey {
	s := make([]byte, ed25519.SeedSize)
	s[0] = seed
	return config.SigningKey{KID: kid, Key: ed25519.NewKeyFromSeed(s)}
}

func TestTokens(t *testing.T) {
	a := Actor{UserID: uuid.New(), SessionID: uuid.New()}
	alpha := NewTokens([]config.SigningKey{key("a1", 1)})

	tok, err := alpha.Issue(a)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := alpha.Verify(tok); err != nil || got != a {
		t.Fatalf("verify own token: %v %v", got, err)
	}

	// Rotation: new key signs, old key still verifies tokens issued before.
	rotated := NewTokens([]config.SigningKey{key("a2", 2), key("a1", 1)})
	if _, err := rotated.Verify(tok); err != nil {
		t.Fatalf("old kid after rotation: %v", err)
	}

	// Another environment's key (alpha token at prod) is rejected (ADR-017 §5).
	prod := NewTokens([]config.SigningKey{key("a1", 9)})
	if _, err := prod.Verify(tok); err == nil {
		t.Fatal("token signed by another key accepted")
	}

	if _, err := alpha.Verify(tok[:len(tok)-2] + "xx"); err == nil {
		t.Fatal("tampered signature accepted")
	}
	if _, err := alpha.Verify("eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0."); err == nil {
		t.Fatal("alg none accepted")
	}

	alpha.now = func() time.Time { return time.Now().Add(AccessTTL + time.Minute) }
	if _, err := alpha.Verify(tok); err == nil {
		t.Fatal("expired token accepted")
	}
}
