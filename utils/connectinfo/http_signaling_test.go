package connectinfo

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSuggestHTTP(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Errorf("expected an unauthenticated GET, got %s", r.Method)
		}
		probes.Add(1)
		switch r.URL.Path {
		case "/v1/join":
			fmt.Fprint(w, `{"protocol":2259,"version":"1.26.70"}`)
		case "/redirect/v1/join":
			http.Redirect(w, r, "/v1/join", http.StatusFound)
		default:
			fmt.Fprint(w, `{"name":"Not a Bedrock status response"}`)
		}
	}))
	defer server.Close()
	input := strings.TrimPrefix(server.URL, "http://")
	secure := "https://" + input
	for _, tc := range []struct {
		name, input, path, failedPath string
		cause                         error
		wantProbe, wantSuggestion     bool
	}{
		{"TLS EOF", input, "", "/v1/join/123", io.EOF, true, true},
		{"HTTP on HTTPS port", input, "", "/v1/join/123", http.ErrSchemeMismatch, true, true},
		{"explicit HTTPS", secure, "", "/v1/join/123", io.EOF, false, false},
		{"unrelated login failure", input, "", "/login", io.EOF, false, false},
		{"unrelated signaling failure", input, "", "/v1/join/123", errors.New("access denied"), false, false},
		{"invalid status response", input, "/invalid", "/invalid/v1/join/123", io.EOF, true, false},
		{"redirect", input, "/redirect", "/redirect/v1/join/123", io.EOF, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes.Store(0)
			signalError := &url.Error{Op: "Post", URL: secure + tc.failedPath, Err: tc.cause}
			cause := fmt.Errorf("signal offer: %w", signalError)
			got := SuggestHTTP(t.Context(), tc.input, secure+tc.path, cause)
			var suggestion *HTTPAddressError
			if errors.As(got, &suggestion) != tc.wantSuggestion || !errors.Is(got, cause) {
				t.Fatalf("got %T, want suggestion: %v", got, tc.wantSuggestion)
			}
			if suggestion != nil && suggestion.Address != server.URL {
				t.Fatalf("suggested %s, want %s", suggestion.Address, server.URL)
			}
			if calls := probes.Load(); calls > 1 || (calls == 1) != tc.wantProbe {
				t.Fatalf("got %d status probes, want one: %v", calls, tc.wantProbe)
			}
		})
	}
}
