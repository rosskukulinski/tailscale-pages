package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rosskukulinski/tailscale-pages/internal/archive"
	"github.com/rosskukulinski/tailscale-pages/internal/audit"
	"github.com/rosskukulinski/tailscale-pages/internal/store"
)

func TestSiteTemplate(t *testing.T) {
	meta := &store.Meta{SourceURL: "https://github.com/o/r", Commit: "0123456789", Ref: "main",
		RunURL: "https://github.com/o/r/actions/runs/1", DeployedBy: "ci"}
	page := sitePage{
		Name: "docs",
		URL:  "https://docs.example.ts.net",
		Deployments: []store.Deployment{
			{ID: "20260102-150405.000-aaaaaa", CreatedAt: time.Now(), Current: true, Meta: meta},
			{ID: "20260101-150405.000-bbbbbb", CreatedAt: time.Now()},
		},
		Audit: []audit.Entry{
			{Time: time.Now(), Action: audit.ActionRollback, Site: "docs", Deployment: "20260102-150405.000-aaaaaa", By: "alice@example.com", Meta: meta},
			{Time: time.Now(), Action: audit.ActionDelete, Site: "docs", By: "<script>"},
		},
	}
	var b strings.Builder
	if err := siteTmpl.Execute(&b, page); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`<a href="https://docs.example.ts.net">docs</a>`,
		"<code>20260102-150405.000-aaaaaa</code> <strong>live</strong>",
		"<code>20260101-150405.000-bbbbbb</code></td>",
		"https://github.com/o/r/commit/0123456789", ">0123456<",
		`<a href="https://github.com/o/r/actions/runs/1">run</a>`,
		"by ci", "rollback", "alice@example.com", "&lt;script&gt;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("site page missing %q", want)
		}
	}
	if strings.Contains(out, "<script>") {
		t.Error("site page did not escape the deployer")
	}
}

func TestIndexLinksSitePage(t *testing.T) {
	var b strings.Builder
	if err := indexTmpl.Execute(&b, []siteInfo{{Site: store.Site{Name: "docs", UpdatedAt: time.Now()}}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `<a href="/sites/docs">`) {
		t.Errorf("index row does not link to the site page:\n%s", b.String())
	}
}

func deploySiteMeta(t *testing.T, st *store.Store, name string, meta *store.Meta) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := archive.Write(&buf, dir); err != nil {
		t.Fatal(err)
	}
	id, err := st.Deploy(name, &buf, meta)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAuditEndpointAndSitePage(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	srv := New(Config{Store: st})
	meta := &store.Meta{Commit: "0123456789", DeployedBy: "ci"}
	v1 := deploySiteMeta(t, st, "docs", meta)
	srv.record(audit.ActionDeploy, "docs", v1, "ci", meta)
	v2 := deploySite(t, st, "docs", "two")
	srv.record(audit.ActionDeploy, "docs", v2, "ci", nil)
	srv.record(audit.ActionRollback, "docs", v1, "alice", srv.findDeployment("docs", v1).Meta)
	srv.record(audit.ActionDeploy, "blog", "b1", "bob", nil)
	srv.record(audit.ActionDelete, "blog", "b1", "bob", nil)

	ctrl := httptest.NewServer(srv.controlHandler())
	defer ctrl.Close()

	auditGet := func(query string) []audit.Entry {
		t.Helper()
		code, body := get(t, ctrl.URL+"/api/audit"+query)
		if code != http.StatusOK {
			t.Fatalf("%s: code %d: %s", query, code, body)
		}
		var out []audit.Entry
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if all := auditGet(""); len(all) != 5 || all[0].Action != audit.ActionDelete {
		t.Fatalf("all: %+v", all)
	}
	docs := auditGet("?site=docs&limit=2")
	if len(docs) != 2 || docs[0].Action != audit.ActionRollback || docs[0].Deployment != v1 || docs[1].Deployment != v2 {
		t.Fatalf("docs: %+v", docs)
	}
	// The rollback records the Meta of the deployment it went back to.
	if docs[0].Meta == nil || docs[0].Meta.Commit != "0123456789" {
		t.Fatalf("rollback meta: %+v", docs[0].Meta)
	}
	if got := auditGet("?limit=5000"); len(got) != 5 {
		t.Fatalf("limit above max: %d entries", len(got))
	}
	for _, q := range []string{"?limit=0", "?limit=-1", "?limit=x", "?site=Not_Valid"} {
		if code, _ := get(t, ctrl.URL+"/api/audit"+q); code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", q, code)
		}
	}

	code, body := get(t, ctrl.URL+"/sites/docs")
	if code != http.StatusOK || !strings.Contains(body, v2) || !strings.Contains(body, "rollback") {
		t.Fatalf("site page: code %d\n%s", code, body)
	}
	// A deleted site keeps its page while it has history.
	code, body = get(t, ctrl.URL+"/sites/blog")
	if code != http.StatusOK || !strings.Contains(body, "delete") || !strings.Contains(body, "No retained deployments.") {
		t.Fatalf("deleted site page: code %d\n%s", code, body)
	}
	if code, _ := get(t, ctrl.URL+"/sites/nosuch"); code != http.StatusNotFound {
		t.Fatalf("unknown site page: code %d, want 404", code)
	}
}
