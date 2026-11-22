// Package config reads the process configuration from environment variables only (BACKEND §15.1).
// Missing or malformed required variables stop the process at startup.
package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

type Mode string

const (
	ModeAPI    Mode = "api"
	ModeWorker Mode = "worker"
	ModeAll    Mode = "all"
)

func (m Mode) RunsAPI() bool    { return m == ModeAPI || m == ModeAll }
func (m Mode) RunsWorker() bool { return m == ModeWorker || m == ModeAll }

// SigningKey is one entry of JWT_SIGNING_KEYS. The first key signs, the rest only verify (BACKEND §7).
type SigningKey struct {
	KID string
	Key ed25519.PrivateKey
}

// Version is MAJOR.MINOR.PATCH, compared field by field.
type Version [3]int

type Config struct {
	Mode          Mode
	HTTPAddr      string
	DatabaseURL   string
	PublicBaseURL string
	LogLevel      slog.Level

	JWTSigningKeys  []SigningKey
	GoogleClientIDs []string

	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3Endpoint        string // empty on AWS, MinIO URL locally

	FXSourceURL string

	// nil = no minimum (check disabled) for that platform.
	MinAppVersionAndroid *Version
	MinAppVersionIOS     *Version

	AndroidPackage    string
	AndroidCertSHA256 []string // Play App Signing key + upload key (BACKEND §14)
	IOSAppID          string   // TEAMID.bundleId
	PlayStoreURL      string
	AppStoreURL       string
}

// Load reads every variable and reports all problems at once.
func Load() (*Config, error) {
	var errs []error
	req := func(name string) string {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
		return v
	}
	opt := func(name, def string) string {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
		return def
	}

	c := &Config{
		Mode:              Mode(opt("APP_MODE", string(ModeAll))),
		HTTPAddr:          opt("HTTP_ADDR", ":8080"),
		DatabaseURL:       req("DATABASE_URL"),
		PublicBaseURL:     strings.TrimRight(req("PUBLIC_BASE_URL"), "/"),
		GoogleClientIDs:   list(req("GOOGLE_CLIENT_IDS")),
		S3Region:          req("S3_REGION"),
		S3Bucket:          req("S3_BUCKET"),
		S3AccessKeyID:     req("S3_ACCESS_KEY_ID"),
		S3SecretAccessKey: req("S3_SECRET_ACCESS_KEY"),
		S3Endpoint:        opt("S3_ENDPOINT", ""),
		// Optional until the worker exists; make it required when the FX job lands.
		FXSourceURL:       opt("FX_SOURCE_URL", ""),
		AndroidPackage:    req("ANDROID_PACKAGE"),
		AndroidCertSHA256: list(req("ANDROID_CERT_SHA256")),
		IOSAppID:          req("IOS_APP_ID"),
		PlayStoreURL:      req("PLAY_STORE_URL"),
		AppStoreURL:       req("APP_STORE_URL"),
	}

	switch c.Mode {
	case ModeAPI, ModeWorker, ModeAll:
	default:
		errs = append(errs, fmt.Errorf("APP_MODE must be api, worker or all, got %q", c.Mode))
	}

	if err := c.LogLevel.UnmarshalText([]byte(opt("LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, fmt.Errorf("LOG_LEVEL: %w", err))
	}

	if raw := os.Getenv("JWT_SIGNING_KEYS"); strings.TrimSpace(raw) == "" {
		errs = append(errs, errors.New("JWT_SIGNING_KEYS is required"))
	} else if keys, err := parseSigningKeys(raw); err != nil {
		errs = append(errs, fmt.Errorf("JWT_SIGNING_KEYS: %w", err))
	} else {
		c.JWTSigningKeys = keys
	}

	for name, dst := range map[string]**Version{
		"MIN_APP_VERSION_ANDROID": &c.MinAppVersionAndroid,
		"MIN_APP_VERSION_IOS":     &c.MinAppVersionIOS,
	} {
		raw := opt(name, "")
		if raw == "" {
			continue
		}
		v, ok := ParseVersion(raw)
		if !ok {
			errs = append(errs, fmt.Errorf("%s must be MAJOR.MINOR.PATCH, got %q", name, raw))
			continue
		}
		*dst = &v
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// ParseVersion accepts exactly MAJOR.MINOR.PATCH with non-negative integers.
func ParseVersion(s string) (Version, bool) {
	var v Version
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 6 {
			return v, false
		}
		n := 0
		for _, ch := range p {
			if ch < '0' || ch > '9' {
				return v, false
			}
			n = n*10 + int(ch-'0')
		}
		v[i] = n
	}
	return v, true
}

// Less compares field by field.
func (v Version) Less(o Version) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

// parseSigningKeys reads "kid:base64key,kid2:base64key2". A key is a 32-byte seed or a 64-byte private key.
func parseSigningKeys(raw string) ([]SigningKey, error) {
	var keys []SigningKey
	for i, entry := range list(raw) {
		kid, b64, ok := strings.Cut(entry, ":")
		if !ok || kid == "" {
			// Never echo the entry: it is a secret.
			return nil, fmt.Errorf("entry #%d is not kid:base64key", i+1)
		}
		b, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", kid, err)
		}
		switch len(b) {
		case ed25519.SeedSize:
			keys = append(keys, SigningKey{KID: kid, Key: ed25519.NewKeyFromSeed(b)})
		case ed25519.PrivateKeySize:
			keys = append(keys, SigningKey{KID: kid, Key: ed25519.PrivateKey(b)})
		default:
			return nil, fmt.Errorf("key %q: want %d or %d bytes, got %d", kid, ed25519.SeedSize, ed25519.PrivateKeySize, len(b))
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("no keys")
	}
	return keys, nil
}

func list(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
