package auth

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tripbunch/backend/internal/platform/config"
)

// AccessTTL is the access token lifetime (FR-USER-02).
const AccessTTL = time.Hour

// Tokens signs and verifies access tokens: JWT EdDSA, claims sub (user_id) + sid (session),
// kid header for key rotation (BACKEND §7, ADR-006). The first key signs, all keys verify.
type Tokens struct {
	keys []config.SigningKey
	now  func() time.Time
}

func NewTokens(keys []config.SigningKey) *Tokens {
	return &Tokens{keys: keys, now: time.Now}
}

type claims struct {
	SessionID string `json:"sid"`
	jwt.RegisteredClaims
}

// Issue returns a signed access token for the session.
func (t *Tokens) Issue(a Actor) (string, error) {
	now := t.now()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims{
		SessionID: a.SessionID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   a.UserID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(AccessTTL)),
		},
	})
	k := t.keys[0]
	tok.Header["kid"] = k.KID
	return tok.SignedString(k.Key)
}

// Verify checks signature (EdDSA only, key picked by kid) and expiry, and returns the caller.
func (t *Tokens) Verify(raw string) (Actor, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		for _, k := range t.keys {
			if k.KID == kid {
				return k.Key.Public().(ed25519.PublicKey), nil
			}
		}
		return nil, fmt.Errorf("unknown kid %q", kid)
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(t.now),
	)
	if err != nil {
		return Actor{}, err
	}
	uid, err1 := uuid.Parse(c.Subject)
	sid, err2 := uuid.Parse(c.SessionID)
	if err := errors.Join(err1, err2); err != nil {
		return Actor{}, fmt.Errorf("bad claims: %w", err)
	}
	return Actor{UserID: uid, SessionID: sid}, nil
}
