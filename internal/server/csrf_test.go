package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tailscale.com/client/tailscale/apitype"

	"github.com/rosskukulinski/tspages/internal/store"
)

// TestControlCrossOriginProtection checks that a page on another origin
// can't make state-changing control-plane requests as the deployer whose
// browser it runs in (#35). Rejected requests never reach the handler, so
// they never call WhoIs; accepted ones do.
func TestControlCrossOriginProtection(t *testing.T) {
	srv := New(Config{Store: &store.Store{Root: t.TempDir()}, ControlHost: "pages", Capability: testCap})
	var whoIsCalls atomic.Int32
	srv.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		whoIsCalls.Add(1)
		return nil, errors.New("test: no identity")
	}
	h := srv.controlHandler()

	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/sites/docs/deploy"},
		{http.MethodPost, "/api/sites/docs/rollback"},
		{http.MethodDelete, "/api/sites/docs"},
		{http.MethodPost, "/api/sites/docs/publish"},
		{http.MethodPost, "/api/sites/docs/unpublish"},
	}
	const host = "pages.example.ts.net"
	cases := []struct {
		name    string
		headers map[string]string
		blocked bool
	}{
		{"cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}, true},
		{"same-site", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://docs-pr-7.example.ts.net"}, true},
		{"origin only", map[string]string{"Origin": "https://docs-pr-7.example.ts.net"}, true},
		{"no headers", nil, false},
		{"same-origin", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://" + host}, false},
		{"user-initiated", map[string]string{"Sec-Fetch-Site": "none"}, false},
	}
	for _, rt := range routes {
		for _, c := range cases {
			t.Run(rt.method+" "+rt.path+" "+c.name, func(t *testing.T) {
				whoIsCalls.Store(0)
				req := httptest.NewRequest(rt.method, "https://"+host+rt.path, strings.NewReader(""))
				for k, v := range c.headers {
					req.Header.Set(k, v)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				reached := whoIsCalls.Load() > 0
				if c.blocked {
					if rec.Code != http.StatusForbidden || reached {
						t.Fatalf("code %d, handler reached %v; want 403 before the handler", rec.Code, reached)
					}
				} else if !reached {
					t.Fatalf("code %d: request didn't reach the handler", rec.Code)
				}
			})
		}
	}

	// Deploy and rollback validate the site name before WhoIs, so an
	// invalid name shows a request got past the check with a 400, and a
	// cross-origin one is still stopped first with a 403.
	for _, p := range []string{"/api/sites/Bad_Name/deploy", "/api/sites/Bad_Name/rollback"} {
		for hdr, want := range map[string]int{"": http.StatusBadRequest, "same-origin": http.StatusBadRequest, "cross-site": http.StatusForbidden, "same-site": http.StatusForbidden} {
			req := httptest.NewRequest(http.MethodPost, "https://"+host+p, nil)
			if hdr != "" {
				req.Header.Set("Sec-Fetch-Site", hdr)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("POST %s Sec-Fetch-Site=%q: code %d, want %d", p, hdr, rec.Code, want)
			}
		}
	}

	// Reads aren't affected, whatever the headers.
	req := httptest.NewRequest(http.MethodGet, "https://"+host+"/api/sites", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("cross-site GET /api/sites: code %d, want 200", rec.Code)
	}
}
