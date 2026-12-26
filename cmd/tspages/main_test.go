package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serve refuses to start without an OAuth client the API accepts, but an
// API that is down doesn't stop it.
func TestDeviceAPI(t *testing.T) {
	const idVar, secretVar = "TSPAGES_OAUTH_CLIENT_ID", "TSPAGES_OAUTH_CLIENT_SECRET"
	for _, tc := range []struct {
		name, id, secret string
		status           int
		wantErr          []string // empty: starts
	}{
		{"accepted", "id", "s3cret", 200, nil},
		{"API down", "id", "s3cret", 503, nil},
		{"rejected", "id", "s3cret", 401, []string{"rejected", "HTTP 401", "devices:core"}},
		{"nothing set", "", "", 200, []string{idVar + " and " + secretVar + " not set", "devices:core"}},
		{"no ID", "", "s3cret", 200, []string{idVar + " not set"}},
		{"no secret", "id", "", 200, []string{secretVar + " not set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"access_token":"tok"}`))
			}))
			defer ts.Close()
			t.Setenv(idVar, tc.id)
			t.Setenv(secretVar, tc.secret)
			api, err := deviceAPI(t.Context(), ts.URL)
			if len(tc.wantErr) == 0 {
				if err != nil || api == nil {
					t.Fatalf("deviceAPI = %v, %v", api, err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't mention %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error leaks the secret: %v", err)
			}
		})
	}
}
