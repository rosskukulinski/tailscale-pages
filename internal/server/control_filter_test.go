package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rosskukulinski/tspages/internal/audit"
	"github.com/rosskukulinski/tspages/internal/store"
)

// Peers of filterEnv's fakeWhoIs.
const (
	viewerAddr   = "100.64.0.1:1234" // view: docs, gone-*
	deployerAddr = "100.64.0.2:1234" // deploy: internal
	nobodyAddr   = "100.64.0.3:1234" // a grant with nothing in it
	unknownAddr  = "100.64.0.9:1234" // WhoIs fails
)

// filterEnv is a control plane with sites docs and internal, and audit
// entries for those and for gone-secret, a deleted site. The newest entry
// is internal's.
func filterEnv(t *testing.T, requireView bool, allowUsers ...string) http.Handler {
	t.Helper()
	st := &store.Store{Root: t.TempDir()}
	srv := New(Config{Store: st, ControlHost: "pages", Capability: testCap, RequireViewGrant: requireView, AllowUsers: allowUsers})
	f := &fakeWhoIs{}
	f.set("100.64.0.1", `{"view":["docs","gone-*"]}`)
	f.set("100.64.0.2", `{"deploy":["internal"]}`)
	f.set("100.64.0.3", `{}`)
	srv.whoIs = f.whoIs

	meta := &store.Meta{SourceURL: "https://github.com/o/private-repo", Commit: "0123456789", DeployedBy: "alice@example.com"}
	d := deploySiteMeta(t, st, "docs", meta)
	srv.record(audit.ActionDeploy, "docs", d, "alice@example.com", meta)
	srv.record(audit.ActionDeploy, "gone-secret", "g1", "bob@example.com", nil)
	srv.record(audit.ActionDelete, "gone-secret", "g1", "bob@example.com", nil)
	i := deploySiteMeta(t, st, "internal", &store.Meta{Ref: "secret-branch", DeployedBy: "carol@example.com"})
	srv.record(audit.ActionDeploy, "internal", i, "carol@example.com", nil)
	return srv.controlHandler()
}

func ctrlGet(h http.Handler, addr, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = addr
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func listedSites(t *testing.T, h http.Handler, addr string) []string {
	t.Helper()
	rec := ctrlGet(h, addr, "/api/sites")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/sites: %d %s", rec.Code, rec.Body)
	}
	var infos []siteInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &infos); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, si := range infos {
		names = append(names, si.Name)
	}
	return names
}

func auditSites(t *testing.T, h http.Handler, addr, query string) []string {
	t.Helper()
	rec := ctrlGet(h, addr, "/api/audit"+query)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/audit%s: %d %s", query, rec.Code, rec.Body)
	}
	var entries []audit.Entry
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatal(err)
	}
	sites := []string{}
	for _, e := range entries {
		sites = append(sites, e.Site)
	}
	return sites
}

func TestControlPlaneFilteredByGrant(t *testing.T) {
	h := filterEnv(t, true)

	cases := []struct {
		name    string
		addr    string
		sites   []string // /api/sites, by name
		audit   []string // sites of /api/audit entries, newest first
		visible []string // sites whose pages and APIs answer
		hidden  []string // sites that answer 404
	}{
		{"view grant", viewerAddr, []string{"docs"}, []string{"gone-secret", "gone-secret", "docs"},
			[]string{"docs", "gone-secret"}, []string{"internal"}},
		{"deploy grant", deployerAddr, []string{"internal"}, []string{"internal"},
			[]string{"internal"}, []string{"docs", "gone-secret"}},
		{"no grant", nobodyAddr, []string{}, []string{},
			nil, []string{"docs", "internal", "gone-secret"}},
		{"unknown peer", unknownAddr, []string{}, []string{},
			nil, []string{"docs", "internal", "gone-secret"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := listedSites(t, h, c.addr); !slices.Equal(got, c.sites) {
				t.Errorf("/api/sites = %v, want %v", got, c.sites)
			}
			if got := auditSites(t, h, c.addr, ""); !slices.Equal(got, c.audit) {
				t.Errorf("/api/audit = %v, want %v", got, c.audit)
			}
			index := ctrlGet(h, c.addr, "/")
			for _, site := range c.hidden {
				if strings.Contains(index.Body.String(), site) {
					t.Errorf("index shows %s:\n%s", site, index.Body)
				}
			}
			for _, site := range c.hidden {
				for _, p := range []string{"/sites/" + site, "/api/sites/" + site + "/deployments", "/api/audit?site=" + site} {
					if rec := ctrlGet(h, c.addr, p); rec.Code != http.StatusNotFound {
						t.Errorf("%s: %d, want 404", p, rec.Code)
					}
				}
			}
			for _, site := range c.visible {
				if rec := ctrlGet(h, c.addr, "/sites/"+site); rec.Code != http.StatusOK {
					t.Errorf("/sites/%s: %d, want 200", site, rec.Code)
				}
				if got := auditSites(t, h, c.addr, "?site="+site); len(got) == 0 {
					t.Errorf("/api/audit?site=%s is empty", site)
				}
			}
		})
	}

	// The limit counts visible entries: internal's is the newest, but the
	// viewer's one entry is gone-secret's.
	if got := auditSites(t, h, viewerAddr, "?limit=1"); !slices.Equal(got, []string{"gone-secret"}) {
		t.Errorf("viewer /api/audit?limit=1 = %v", got)
	}
	// A hidden site answers like one that doesn't exist.
	hidden := ctrlGet(h, viewerAddr, "/api/sites/internal/deployments")
	missing := ctrlGet(h, deployerAddr, "/api/sites/nosuch-internal/deployments")
	if hidden.Code != missing.Code || hidden.Body.String() != missing.Body.String() {
		t.Errorf("hidden: %d %s; missing: %d %s", hidden.Code, hidden.Body, missing.Code, missing.Body)
	}
	// whoami stays open, so a refused caller can see why.
	if rec := ctrlGet(h, nobodyAddr, "/api/whoami"); rec.Code != http.StatusOK {
		t.Errorf("whoami: %d %s", rec.Code, rec.Body)
	}
}

func TestControlPlaneAllowUsersSeeEverything(t *testing.T) {
	// fakeWhoIs identifies every known peer as alice@example.com.
	h := filterEnv(t, true, "alice@example.com")
	if got := listedSites(t, h, nobodyAddr); !slices.Equal(got, []string{"docs", "internal"}) {
		t.Errorf("/api/sites = %v", got)
	}
	if got := auditSites(t, h, nobodyAddr, ""); len(got) != 4 {
		t.Errorf("/api/audit = %v", got)
	}
}

func TestControlPlaneUnfilteredWithoutFlag(t *testing.T) {
	h := filterEnv(t, false)
	if got := listedSites(t, h, unknownAddr); !slices.Equal(got, []string{"docs", "internal"}) {
		t.Errorf("/api/sites = %v", got)
	}
	if got := auditSites(t, h, unknownAddr, ""); len(got) != 4 {
		t.Errorf("/api/audit = %v", got)
	}
	for _, p := range []string{"/sites/internal", "/sites/gone-secret", "/api/sites/internal/deployments"} {
		if rec := ctrlGet(h, unknownAddr, p); rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}
