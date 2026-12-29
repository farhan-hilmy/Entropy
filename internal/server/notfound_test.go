package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestUnknownAPIPathIsAJSON404(t *testing.T) {
	ui := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>Entropy</title>")}}
	h := New(nil, ui) // the routes tried here never reach the app

	for _, tc := range []struct {
		path, wantType string
		wantStatus     int
	}{
		{"/api/statsu", "application/json", http.StatusNotFound},
		{"/api/runs/abc/nope", "application/json", http.StatusNotFound},
		{"/runs", "text/html", http.StatusOK}, // a UI route still gets the page
	} {
		res := httptest.NewRecorder()
		h.ServeHTTP(res, httptest.NewRequest("GET", tc.path, nil))
		if res.Code != tc.wantStatus || !strings.HasPrefix(res.Header().Get("Content-Type"), tc.wantType) {
			t.Errorf("GET %s: %d %s, want %d %s", tc.path, res.Code, res.Header().Get("Content-Type"), tc.wantStatus, tc.wantType)
		}
	}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest("GET", "/api/statsu", nil))
	if !strings.Contains(res.Body.String(), "no such API endpoint: GET /api/statsu") {
		t.Errorf("body: %s", res.Body.String())
	}
}
