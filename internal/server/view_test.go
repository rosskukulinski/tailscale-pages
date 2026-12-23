package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/store"
)

const testCap = "github.com/rosskukulinski/tspages"

// fakeWhoIs maps peer IPs to raw capability values of testCap. A peer
// that isn't in the map is unknown (WhoIs fails). It counts calls.
type fakeWhoIs struct {
	mu    sync.Mutex
	peers map[string][]string // ip -> JSON values of testCap
	calls atomic.Int64
}

func (f *fakeWhoIs) set(ip string, grants ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peers == nil {
		f.peers = map[string][]string{}
	}
	f.peers[ip] = grants
}

func (f *fakeWhoIs) whoIs(_ context.Context, remoteAddr string) (*apitype.WhoIsResponse, error) {
	f.calls.Add(1)
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	grants, ok := f.peers[ap.Addr().String()]
	f.mu.Unlock()
	if !ok {
		return nil, errors.New("no match for IP:port")
	}
	cm := tailcfg.PeerCapMap{}
	for _, g := range grants {
		cm[testCap] = append(cm[testCap], tailcfg.RawMessage(g))
	}
	return &apitype.WhoIsResponse{
		Node:        &tailcfg.Node{ComputedName: "laptop"},
		UserProfile: &tailcfg.UserProfile{LoginName: "alice@example.com"},
		CapMap:      cm,
	}, nil
}

func viewReq(remoteAddr, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remoteAddr
	return r
}

// gatedSite deploys a site with content, a custom 404 and _headers, and
// returns its handler behind a view gate.
func gatedSite(t *testing.T, f *fakeWhoIs) http.Handler {
	t.Helper()
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html":  "secret home page",
		"404.html":    "secret not found page",
		"private.txt": "secret file",
		"_headers":    "/*\n  X-Site-Header: secret\n",
		"_redirects":  "/old /private.txt 301\n",
	})
	return siteHandler(st, "docs", newViewGate("docs", testCap, f.whoIs))
}

func TestViewGateAllowsAndDenies(t *testing.T) {
	f := &fakeWhoIs{}
	f.set("100.64.0.1", `{"view":["docs"]}`)
	f.set("100.64.0.2", `{"view":["blog"]}`)
	f.set("100.64.0.3", `{"deploy":["docs"]}`) // deploy alone doesn't grant view
	f.set("100.64.0.4")                        // no grant at all
	f.set("100.64.0.5", `{"view":"docs"}`)     // malformed: not a list
	f.set("100.64.0.6", `{"view":["blog"]}`, `{"view":["docs"]}`)
	h := gatedSite(t, f)

	cases := []struct {
		addr string
		want int
	}{
		{"100.64.0.1:1000", http.StatusOK},
		{"100.64.0.2:1000", http.StatusForbidden},
		{"100.64.0.3:1000", http.StatusForbidden},
		{"100.64.0.4:1000", http.StatusForbidden},
		{"100.64.0.5:1000", http.StatusForbidden},
		{"100.64.0.6:1000", http.StatusOK},
		{"100.64.0.99:1000", http.StatusForbidden}, // unknown peer
		{"not-an-addr", http.StatusForbidden},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, viewReq(c.addr, "/"))
		if rec.Code != c.want {
			t.Errorf("%s: code %d, want %d", c.addr, rec.Code, c.want)
		}
		if c.want == http.StatusOK && rec.Body.String() != "secret home page" {
			t.Errorf("%s: body %q", c.addr, rec.Body.String())
		}
	}
}

// A 403 must not reveal the site's files, 404 page, headers or redirects,
// whatever the path or method.
func TestViewForbiddenLeaksNothing(t *testing.T) {
	f := &fakeWhoIs{}
	f.set("100.64.0.4")
	h := gatedSite(t, f)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		for _, p := range []string{"/", "/private.txt", "/missing", "/old", "/_headers"} {
			r := viewReq("100.64.0.4:1000", p)
			r.Method = method
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: code %d, want 403", method, p, rec.Code)
			}
			if body := rec.Body.String(); strings.Contains(body, "secret") || strings.Contains(body, "docs") {
				t.Errorf("%s %s: 403 body leaks content: %q", method, p, body)
			}
			hdr := rec.Header()
			for _, k := range []string{"X-Site-Header", "Location", "ETag", "Last-Modified", "Allow"} {
				if v := hdr.Get(k); v != "" {
					t.Errorf("%s %s: 403 has %s: %q", method, p, k, v)
				}
			}
			if hdr.Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s: Cache-Control %q, want no-store", method, p, hdr.Get("Cache-Control"))
			}
		}
	}
}

func TestViewGlobs(t *testing.T) {
	cases := []struct {
		grant string
		site  string
		want  bool
	}{
		{`{"view":["*"]}`, "docs", true},
		{`{"view":["internal-*"]}`, "internal-wiki", true},
		{`{"view":["internal-*"]}`, "internal", false},
		{`{"view":["internal-*"]}`, "docs", false},
		{`{"view":["docs","internal-*"]}`, "docs", true},
		{`{"view":["docs"]}`, "docs-pr-1", false},
		{`{"view":["docs-pr-?"]}`, "docs-pr-1", true},
		{`{"view":[]}`, "docs", false},
		{`{"view":["[bad"]}`, "docs", false},
	}
	for _, c := range cases {
		f := &fakeWhoIs{}
		f.set("100.64.0.1", c.grant)
		g := newViewGate(c.site, testCap, f.whoIs)
		if got := g.allow(viewReq("100.64.0.1:1", "/")); got != c.want {
			t.Errorf("grant %s, site %q: allow = %v, want %v", c.grant, c.site, got, c.want)
		}
	}
}

func TestViewGateCache(t *testing.T) {
	f := &fakeWhoIs{}
	f.set("100.64.0.1", `{"view":["docs"]}`)
	f.set("100.64.0.2")
	g := newViewGate("docs", testCap, f.whoIs)
	now := time.Unix(1_000_000, 0)
	g.now = func() time.Time { return now }

	// Allowed: one WhoIs per IP, whatever the source port, until the TTL.
	for port := 1; port <= 3; port++ {
		if !g.allow(viewReq(fmt.Sprintf("100.64.0.1:%d", port), "/")) {
			t.Fatal("allowed peer denied")
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("WhoIs calls = %d, want 1", n)
	}

	// A revoked grant takes effect once the allow entry expires.
	f.set("100.64.0.1")
	now = now.Add(viewAllowTTL - time.Second)
	if !g.allow(viewReq("100.64.0.1:4", "/")) {
		t.Fatal("cached allow not used")
	}
	now = now.Add(2 * time.Second)
	if g.allow(viewReq("100.64.0.1:5", "/")) {
		t.Fatal("revoked grant still allowed after TTL")
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("WhoIs calls = %d, want 2", n)
	}

	// Denials are cached too, but only briefly.
	f.calls.Store(0)
	g.allow(viewReq("100.64.0.2:1", "/"))
	g.allow(viewReq("100.64.0.2:2", "/"))
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("denial: WhoIs calls = %d, want 1", n)
	}
	f.set("100.64.0.2", `{"view":["docs"]}`)
	now = now.Add(viewDenyTTL)
	if !g.allow(viewReq("100.64.0.2:3", "/")) {
		t.Fatal("new grant not picked up after deny TTL")
	}

	// WhoIs errors aren't cached.
	f.calls.Store(0)
	g.allow(viewReq("100.64.0.9:1", "/"))
	g.allow(viewReq("100.64.0.9:2", "/"))
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("errors: WhoIs calls = %d, want 2", n)
	}
}

func TestViewGateCacheBounded(t *testing.T) {
	g := newViewGate("docs", testCap, func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return &apitype.WhoIsResponse{}, nil
	})
	for i := 0; i < viewCacheLimit*2+10; i++ {
		ip := netip.AddrFrom4([4]byte{100, 64, byte(i >> 8), byte(i)})
		g.allow(viewReq(netip.AddrPortFrom(ip, 1).String(), "/"))
	}
	g.mu.Lock()
	n := len(g.cache)
	g.mu.Unlock()
	if n > viewCacheLimit {
		t.Fatalf("cache has %d entries, limit %d", n, viewCacheLimit)
	}
}

// Run with -race: concurrent requests share the cache.
func TestViewGateConcurrent(t *testing.T) {
	f := &fakeWhoIs{}
	for i := 0; i < 8; i++ {
		f.set(fmt.Sprintf("100.64.0.%d", i), `{"view":["docs"]}`)
	}
	h := gatedSite(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, viewReq(fmt.Sprintf("100.64.0.%d:%d", i%10, j), "/"))
				want := http.StatusOK
				if i%10 >= 8 {
					want = http.StatusForbidden
				}
				if rec.Code != want {
					t.Errorf("peer %d: code %d, want %d", i%10, rec.Code, want)
				}
			}
		}(i)
	}
	wg.Wait()
}

// With -require-view-grant off (the default), site nodes serve everyone
// and never call WhoIs.
func TestSiteNodeHandlerFlagOff(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{"index.html": "hello"})
	s := New(Config{Store: st, Capability: testCap})
	h, err := s.siteNodeHandler(nil, "docs") // nil: no tsnet node, so no WhoIs
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, viewReq("100.64.0.99:1", "/"))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("flag off: code %d, body %q", rec.Code, rec.Body.String())
	}
}
