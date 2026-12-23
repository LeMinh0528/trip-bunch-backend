package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tripbunch/backend/internal/platform/config"
)

func TestWebPages(t *testing.T) {
	mux := http.NewServeMux()
	if err := registerWeb(mux, &config.Config{}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/": "<h1>TripBunch</h1>", "/privacy": "Privacy &amp; Security", "/terms": "/privacy", "/nope": ""} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if want == "" {
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404", path, rec.Code)
			}
			continue
		}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: status %d, body missing %q", path, rec.Code, want)
		}
	}
}
