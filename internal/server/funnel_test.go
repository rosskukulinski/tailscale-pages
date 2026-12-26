package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/audit"
	"github.com/rosskukulinski/tspages/internal/store"
)

// funnelEnv is a Server with no tsnet: callers are identified by the
// X-Test-Rule header (a capRule as JSON), and "Funnel" listeners are plain
// loopback TCP listeners.
type funnelEnv struct {
	t       *testing.T
	st      *store.Store
	srv     *Server
	api     http.Handler
	denyErr error // returned by listenFunnel when set
	opened  []string
}

func newFunnelEnv(t *testing.T, st *store.Store) *funnelEnv {
	t.Helper()
	e := &funnelEnv{t: t, st: st}
	e.srv = New(Config{Store: st, StateDir: t.TempDir(), ControlHost: "pages", Capability: testCap, AllowUsers: []string{"boot@example.com"}})
	e.srv.whoIs = func(ctx context.Context, _ string) (*apitype.WhoIsResponse, error) {
		return nil, errors.New("no identity in context")
	}
	e.srv.listenFunnel = func(n *node) (net.Listener, error) {
		if e.denyErr != nil {
			return nil, e.denyErr
		}
		e.opened = append(e.opened, n.hostname)
		return net.Listen("tcp", "127.0.0.1:0")
	}
	e.srv.closeFunnel = func(_ *node, ln net.Listener) error { return ln.Close() }
	e.api = e.srv.controlHandler()
	return e
}

// addNode registers a running site node, as ensureSite would after startNode.
func (e *funnelEnv) addNode(name string) *node {
	n := &node{hostname: name, fqdn: name + ".example.ts.net", handler: siteHandler(e.st, name, nil)}
	e.srv.mu.Lock()
	e.srv.sites[name] = n
	e.srv.mu.Unlock()
	e.t.Cleanup(n.close)
	return n
}

func (e *funnelEnv) do(method, path, login string, rule *capRule) *httptest.ResponseRecorder {
	e.t.Helper()
	e.srv.whoIs = func(ctx context.Context, _ string) (*apitype.WhoIsResponse, error) {
		resp := &apitype.WhoIsResponse{
			Node:        &tailcfg.Node{ComputedName: "laptop"},
			UserProfile: &tailcfg.UserProfile{LoginName: login},
		}
		if rule != nil {
			b, _ := json.Marshal(rule)
			resp.CapMap = tailcfg.PeerCapMap{testCap: {tailcfg.RawMessage(b)}}
		}
		return resp, nil
	}
	rec := httptest.NewRecorder()
	e.api.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func getVia(ln net.Listener) (string, error) {
	resp, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestPublishAuthorization(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deploySite(t, st, "docs", "hello")
	e := newFunnelEnv(t, st)
	e.addNode("docs")

	cases := []struct {
		name  string
		login string
		rule  *capRule
		want  int
	}{
		{"no grant", "alice@example.com", nil, http.StatusForbidden},
		{"deploy grant only", "alice@example.com", &capRule{Deploy: []string{"*"}}, http.StatusForbidden},
		{"bootstrap user", "boot@example.com", nil, http.StatusForbidden},
		{"other site", "alice@example.com", &capRule{Public: []string{"blog"}}, http.StatusForbidden},
		{"glob", "alice@example.com", &capRule{Public: []string{"do*"}}, http.StatusOK},
	}
	for _, c := range cases {
		for _, action := range []string{"publish", "unpublish"} {
			rec := e.do("POST", "/api/sites/docs/"+action, c.login, c.rule)
			if rec.Code != c.want {
				t.Errorf("%s: %s = %d %s, want %d", c.name, action, rec.Code, rec.Body, c.want)
			}
		}
	}

	grant := &capRule{Public: []string{"*"}}
	if rec := e.do("POST", "/api/sites/nope/publish", "alice@example.com", grant); rec.Code != http.StatusNotFound {
		t.Errorf("publish missing site = %d", rec.Code)
	}
	// The control plane's own hostname is not a site name, so it can't be
	// published even with a "*" grant.
	if rec := e.do("POST", "/api/sites/pages/publish", "alice@example.com", grant); rec.Code != http.StatusBadRequest {
		t.Errorf("publish control host = %d", rec.Code)
	}
	for _, h := range e.opened {
		if h == "pages" {
			t.Error("opened a Funnel listener for the control plane")
		}
	}
}

func TestPublishLifecycle(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deploySite(t, st, "docs", "hello from docs")
	e := newFunnelEnv(t, st)
	n := e.addNode("docs")
	grant := &capRule{Public: []string{"docs"}}

	// A policy without the funnel attribute fails the request and records nothing.
	e.denyErr = errors.New(`Funnel not available; "funnel" node attribute not set`)
	rec := e.do("POST", "/api/sites/docs/publish", "alice@example.com", grant)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `nodeAttrs`) {
		t.Fatalf("publish without funnel attr = %d %s", rec.Code, rec.Body)
	}
	if cfg, _ := st.Settings("docs"); cfg.Public || n.isPublic() {
		t.Fatal("failed publish left the site public")
	}
	e.denyErr = nil

	rec = e.do("POST", "/api/sites/docs/publish", "alice@example.com", grant)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish = %d %s", rec.Code, rec.Body)
	}
	var pr publishResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &pr)
	if !pr.Public || pr.URL != "https://docs.example.ts.net" {
		t.Fatalf("publish response = %+v", pr)
	}
	if cfg, _ := st.Settings("docs"); !cfg.Public {
		t.Fatal("publish not persisted")
	}
	ln := n.funnelLn
	// The Funnel listener serves the site, with no tailnet identity.
	if body, err := getVia(ln); err != nil || body != "hello from docs" {
		t.Fatalf("GET via Funnel = %q, %v", body, err)
	}
	// Publishing again is a no-op.
	if rec := e.do("POST", "/api/sites/docs/publish", "alice@example.com", grant); rec.Code != http.StatusOK || len(e.opened) != 1 {
		t.Fatalf("republish = %d, opened %v", rec.Code, e.opened)
	}

	// /api/sites reports it.
	rec = e.do("GET", "/api/sites", "alice@example.com", nil)
	var infos []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &infos)
	if len(infos) != 1 || infos[0]["public"] != true || infos[0]["public_live"] != true {
		t.Fatalf("/api/sites = %s", rec.Body)
	}

	// A deploy keeps the site public.
	deploySite(t, st, "docs", "v2")
	if body, err := getVia(ln); err != nil || body != "v2" {
		t.Fatalf("GET via Funnel after deploy = %q, %v", body, err)
	}
	if cfg, _ := st.Settings("docs"); !cfg.Public {
		t.Fatal("deploy reset public")
	}

	// The site page shows it.
	if rec := e.do("GET", "/sites/docs", "alice@example.com", nil); !strings.Contains(rec.Body.String(), "<strong>public</strong> on the internet") {
		t.Fatalf("/sites/docs = %d %s", rec.Code, rec.Body)
	}

	rec = e.do("POST", "/api/sites/docs/unpublish", "alice@example.com", grant)
	if rec.Code != http.StatusOK {
		t.Fatalf("unpublish = %d %s", rec.Code, rec.Body)
	}
	// Unpublishing again is a no-op and isn't recorded twice.
	if rec := e.do("POST", "/api/sites/docs/unpublish", "alice@example.com", grant); rec.Code != http.StatusOK {
		t.Fatalf("second unpublish = %d", rec.Code)
	}
	entries, _, err := e.srv.audit.Read("docs", 10)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, en := range entries {
		if en.Action == audit.ActionPublish || en.Action == audit.ActionUnpublish {
			if en.By != "alice@example.com" || en.Deployment == "" {
				t.Errorf("audit entry = %+v", en)
			}
			actions = append(actions, en.Action)
		}
	}
	if strings.Join(actions, ",") != "unpublish,publish" && strings.Join(actions, ",") != "publish,unpublish" {
		t.Fatalf("audit actions = %v, want one publish and one unpublish", actions)
	}
	if rec := e.do("GET", "/sites/docs", "alice@example.com", nil); !strings.Contains(rec.Body.String(), "tailnet only") {
		t.Fatalf("/sites/docs after unpublish = %s", rec.Body)
	}
	if cfg, _ := st.Settings("docs"); cfg.Public || n.isPublic() {
		t.Fatal("still public after unpublish")
	}
	if _, err := getVia(ln); err == nil {
		t.Fatal("Funnel listener still serving after unpublish")
	}
}

// After a restart, a public site's node comes back up on Funnel.
func TestRestoreFunnel(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deploySite(t, st, "docs", "hi")
	deploySite(t, st, "blog", "hi")
	if err := st.SetPublic("docs", true); err != nil {
		t.Fatal(err)
	}
	e := newFunnelEnv(t, st)
	docs, blog := e.addNode("docs"), e.addNode("blog")
	e.srv.restoreFunnel("docs", docs)
	e.srv.restoreFunnel("blog", blog)
	if !docs.isPublic() || blog.isPublic() {
		t.Fatalf("after restore: docs public=%v blog public=%v", docs.isPublic(), blog.isPublic())
	}
	if body, err := getVia(docs.funnelLn); err != nil || body != "hi" {
		t.Fatalf("GET via Funnel = %q, %v", body, err)
	}

	// If Funnel can't come up, the site stays on the tailnet and the
	// index shows the setting as not live.
	e.srv.setFunnel(docs, false)
	e.denyErr = errors.New("no funnel")
	e.srv.restoreFunnel("docs", docs)
	infos, err := e.srv.siteInfos()
	if err != nil {
		t.Fatal(err)
	}
	for _, si := range infos {
		if si.Name == "docs" && (!si.Public || si.PublicLive) {
			t.Fatalf("docs info = %+v", si)
		}
	}
}

// Funnel visitors get the same handler as tailnet ones: gzip and ETags.
func TestFunnelServesCompressed(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	page := "<!doctype html><p>" + strings.Repeat("hello funnel ", 200) + "</p>"
	deploySite(t, st, "docs", page)
	e := newFunnelEnv(t, st)
	n := e.addNode("docs")
	if err := e.srv.setFunnel(n, true); err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, _ := http.NewRequest("GET", "http://"+n.funnelLn.Addr().String()+"/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if resp.Header.Get("Content-Encoding") != "gzip" || etag == "" {
		t.Fatalf("via Funnel: Content-Encoding=%q ETag=%q", resp.Header.Get("Content-Encoding"), etag)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET via Funnel = %d", resp.StatusCode)
	}
}

// With -require-view-grant, Funnel requests to a public site skip the view
// check (they have no tailnet identity), while tailnet requests are still
// checked. Funnel gets the node's own handler, so _headers and _redirects
// apply there too.
func TestFunnelSkipsViewGate(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html": "public home",
		"_headers":   "/*\n  X-Site: docs\n",
		"_redirects": "/old /new 301\n",
	})
	e := newFunnelEnv(t, st)
	who := &fakeWhoIs{} // no peer has a view grant
	n := e.addNode("docs")
	n.handler = siteHandler(st, "docs", newViewGate("docs", testCap, who.whoIs))

	// Tailnet: denied, before and after publishing.
	check := func(when string) {
		t.Helper()
		rec := httptest.NewRecorder()
		n.handler.ServeHTTP(rec, viewReq("100.64.0.5:1234", "/"))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("tailnet request %s: %d, want 403", when, rec.Code)
		}
	}
	check("before publish")
	if err := e.srv.setFunnel(n, true); err != nil {
		t.Fatal(err)
	}
	check("after publish")

	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := "http://" + n.funnelLn.Addr().String()
	calls := who.calls.Load()
	resp, err := c.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "public home" || resp.Header.Get("X-Site") != "docs" {
		t.Fatalf("Funnel GET / = %d %q X-Site=%q", resp.StatusCode, body, resp.Header.Get("X-Site"))
	}
	resp, err = c.Get(base + "/old")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/new" {
		t.Fatalf("Funnel GET /old = %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got := who.calls.Load(); got != calls {
		t.Fatalf("Funnel requests called WhoIs %d times", got-calls)
	}
}

// restoreFunnel runs inside ensureSite's pending-start flow: callers
// waiting on a starting public site get it already on Funnel, and an
// unpublish during the start wins.
func TestRestoreFunnelDuringStart(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deploySite(t, st, "docs", "hi")
	if err := st.SetPublic("docs", true); err != nil {
		t.Fatal(err)
	}
	e := newFunnelEnv(t, st)
	f := newFakeStarter("docs")
	e.srv.startNode = f.start
	e.srv.ctx = t.Context()

	got := make(chan *node, 2)
	for range 2 {
		go func() {
			n, err := e.srv.ensureSite("docs")
			if err != nil {
				t.Error(err)
			}
			got <- n
		}()
	}
	f.waitEntered(t, "docs")
	f.release("docs")
	n1, n2 := <-got, <-got
	if n1 != n2 || !n1.isPublic() {
		t.Fatalf("waiters got %p, %p; public=%v", n1, n2, n1 != nil && n1.isPublic())
	}
	if len(e.opened) != 1 {
		t.Fatalf("opened Funnel %d times", len(e.opened))
	}

	// Unpublish while a (re)start is pending: it waits for the node and
	// closes the Funnel listener the start restored.
	e.srv.removeSite("docs") // closes n1
	f2 := newFakeStarter("docs")
	e.srv.startNode = f2.start
	started := make(chan *node, 1)
	go func() { n, _ := e.srv.ensureSite("docs"); started <- n }()
	f2.waitEntered(t, "docs")
	unpub := make(chan int, 1)
	go func() {
		unpub <- e.do("POST", "/api/sites/docs/unpublish", "alice@example.com", &capRule{Public: []string{"*"}}).Code
	}()
	time.Sleep(20 * time.Millisecond) // let unpublish record the setting and wait
	f2.release("docs")
	if code := <-unpub; code != http.StatusOK {
		t.Fatalf("unpublish = %d", code)
	}
	n := <-started
	t.Cleanup(n.close)
	if n.isPublic() {
		t.Fatal("node is on Funnel after an unpublish during its start")
	}
}
