package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"entropy/internal/app"
)

func TestOriginComesFromTheClientHeaders(t *testing.T) {
	for _, tc := range []struct {
		client, agent, want string
	}{
		{"ui", "", "ui"},
		{"mcp", "claude-code", "mcp: claude-code"},
		{"mcp", "", "mcp"},
		{"", "", "api"},
		{"something", "x", "api"},
		{"mcp", strings.Repeat("a", 100), "mcp: " + strings.Repeat("a", 64)},
	} {
		var got context.Context
		h := withOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Context() }))
		req := httptest.NewRequest("POST", "/api/experiments/x/run", nil)
		if tc.client != "" {
			req.Header.Set("X-Entropy-Client", tc.client)
		}
		if tc.agent != "" {
			req.Header.Set("X-Entropy-Agent", tc.agent)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if via := app.OriginOf(got).Via; via != tc.want {
			t.Errorf("client %q, agent %q: via %q, want %q", tc.client, tc.agent, via, tc.want)
		}
	}
}
