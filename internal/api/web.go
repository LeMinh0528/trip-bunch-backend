package api

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"tripbunch/backend/internal/platform/config"
)

// ponytail: privacy.html / terms.html are copies of app/trip-bunch-web (alpha serves that folder from
// Cloudflare Pages; go:embed cannot reach outside this package). Edit both, or move alpha onto this server.
//
//go:embed invite.html home.html privacy.html terms.html
var webFiles embed.FS

// registerWeb serves the non-/v1 endpoints browsers and OSes call on tripbunchapp.com (BACKEND §14).
func registerWeb(mux *http.ServeMux, cfg *config.Config) error {
	assetLinks, err := json.Marshal([]any{map[string]any{
		"relation": []string{"delegate_permission/common.handle_all_urls"},
		"target": map[string]any{
			"namespace":                "android_app",
			"package_name":             cfg.AndroidPackage,
			"sha256_cert_fingerprints": cfg.AndroidCertSHA256,
		},
	}})
	if err != nil {
		return fmt.Errorf("assetlinks: %w", err)
	}
	aasa, err := json.Marshal(map[string]any{
		"applinks": map[string]any{
			"details": []any{map[string]any{
				"appIDs":     []string{cfg.IOSAppID},
				"components": []any{map[string]string{"/": "/i/*"}},
			}},
		},
	})
	if err != nil {
		return fmt.Errorf("apple-app-site-association: %w", err)
	}
	tmpl, err := template.ParseFS(webFiles, "invite.html")
	if err != nil {
		return fmt.Errorf("invite template: %w", err)
	}

	// JSON, 200, no redirect: Android / iOS refuse anything else (BACKEND §14).
	staticJSON := func(body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Write(body)
		}
	}
	mux.HandleFunc("GET /.well-known/assetlinks.json", staticJSON(assetLinks))
	mux.HandleFunc("GET /.well-known/apple-app-site-association", staticJSON(aasa))

	// Home page + privacy policy URLs required by the Google OAuth consent screen and both stores.
	for pattern, file := range map[string]string{"GET /{$}": "home.html", "GET /privacy": "privacy.html", "GET /terms": "terms.html"} {
		body, err := webFiles.ReadFile(file)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Write(body)
		})
	}

	// Only reached when the app is not installed. Never looks the token up and never shows trip
	// or member names; no deferred deep link in 1.0.0 (FR-MEM-14, SCR-016 §1.2).
	mux.HandleFunc("GET /i/{token}", func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		if !joinToken(token) {
			http.NotFound(w, r)
			return
		}
		page := inviteCopy[inviteLang(r.Header.Get("Accept-Language"))]
		page.AppStoreURL = cfg.AppStoreURL
		page.PlayStoreURL = cfg.PlayStoreURL
		// ponytail: "Open TripBunch" re-opens the same https link; iOS does not hand a same-domain
		// tap to Universal Links. Switch to a custom scheme / intent:// once SCR-016 open question 3 is decided.
		page.OpenURL = cfg.PublicBaseURL + "/i/" + token
		ua := r.UserAgent()
		switch {
		case strings.Contains(ua, "iPhone") || strings.Contains(ua, "iPad") || strings.Contains(ua, "iPod"):
			page.ShowAppStore, page.ShowOpenApp = true, true
		case strings.Contains(ua, "Android"):
			page.ShowPlayStore, page.ShowOpenApp = true, true
		default: // desktop (and iPadOS that reports a Mac UA)
			page.ShowAppStore, page.ShowPlayStore, page.IsDesktop = true, true, true
		}

		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "private, max-age=300") // varies by UA: keep it out of the Cloudflare cache
		h.Set("Vary", "User-Agent, Accept-Language")
		h.Set("Referrer-Policy", "no-referrer") // the URL carries the join token
		h.Set("X-Robots-Tag", "noindex")
		if err := tmpl.Execute(w, page); err != nil {
			slog.ErrorContext(r.Context(), "invite page", "err", err)
		}
	})
	return nil
}

type invitePage struct {
	Lang, Title, Heading, Body, AppStore, PlayStore, OpenApp, UsePhone string

	AppStoreURL, PlayStoreURL, OpenURL       string
	ShowAppStore, ShowPlayStore, ShowOpenApp bool
	IsDesktop                                bool
}

var inviteCopy = map[string]invitePage{
	"vi": {
		Lang:      "vi",
		Title:     "Lời mời tham gia chuyến đi · TripBunch",
		Heading:   "Bạn được mời vào một chuyến đi",
		Body:      "Cài TripBunch, rồi bấm lại link này hoặc quét lại mã QR để chọn tên và tham gia.",
		AppStore:  "Tải trên App Store",
		PlayStore: "Tải trên Google Play",
		OpenApp:   "Đã cài app? Mở TripBunch",
		UsePhone:  "Mở link này trên điện thoại",
	},
	"en": {
		Lang:      "en",
		Title:     "Trip invitation · TripBunch",
		Heading:   "You're invited to a trip",
		Body:      "Install TripBunch, then tap this link again or scan the QR code again to pick your name and join.",
		AppStore:  "Download on the App Store",
		PlayStore: "Get it on Google Play",
		OpenApp:   "Already have the app? Open TripBunch",
		UsePhone:  "Open this link on your phone",
	},
}

// inviteLang picks vi or en from Accept-Language, vi by default.
// ponytail: takes the first vi/en tag in header order and ignores q-weights; browsers already
// list languages by preference.
func inviteLang(header string) string {
	for _, part := range strings.Split(header, ",") {
		tag, _, _ := strings.Cut(part, ";")
		primary, _, _ := strings.Cut(strings.TrimSpace(tag), "-")
		switch strings.ToLower(primary) {
		case "vi":
			return "vi"
		case "en":
			return "en"
		}
	}
	return "vi"
}
