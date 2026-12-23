package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/client"
	"github.com/rosskukulinski/tspages/internal/store"
)

const managedMsg = "managed by sites.yaml (repo o/r, branch gh-pages)"

func managedBy(site string) string {
	if site == "docs" {
		return "repo o/r, branch gh-pages"
	}
	return ""
}

// Sites deployed from a branch by sites.yaml refuse API deploys and
// deletes with 409, but can still be rolled back.
func TestManagedSiteRefusesDeployAndDelete(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	v1 := deploySite(t, st, "docs", "one")
	deploySite(t, st, "docs", "two")
	e := newFunnelEnv(t, st)
	e.srv.cfg.ManagedBy = managedBy
	e.addNode("docs")
	deployer := &capRule{Deploy: []string{"*"}}

	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/sites/docs/deploy"},
		{http.MethodDelete, "/api/sites/docs"},
	} {
		rec := e.do(c.method, c.path, "alice@example.com", deployer)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), managedMsg) {
			t.Errorf("%s %s = %d %s, want 409 %q", c.method, c.path, rec.Code, rec.Body, managedMsg)
		}
	}
	// Authorization still comes first.
	if rec := e.do(http.MethodDelete, "/api/sites/docs", "mallory@example.com", nil); rec.Code != http.StatusForbidden {
		t.Errorf("unauthorized delete = %d, want 403", rec.Code)
	}
	if cur, err := st.Current("docs"); err != nil || filepath.Base(cur) == v1 {
		t.Fatalf("refused requests changed the site: %q, %v", cur, err)
	}

	rec := e.do(http.MethodPost, "/api/sites/docs/rollback", "alice@example.com", deployer)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback = %d %s", rec.Code, rec.Body)
	}
	if cur, _ := st.Current("docs"); filepath.Base(cur) != v1 {
		t.Fatalf("after rollback current = %q, want %q", cur, v1)
	}

	// Other sites are unaffected.
	if rec := e.do(http.MethodDelete, "/api/sites/blog", "alice@example.com", deployer); rec.Code != http.StatusNotFound {
		t.Errorf("delete unmanaged missing site = %d, want 404", rec.Code)
	}
}

// The CLI's client surfaces the 409 message, even mid-upload.
func TestManagedSiteClientError(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	e := newFunnelEnv(t, st)
	e.srv.cfg.ManagedBy = managedBy
	b, _ := json.Marshal(capRule{Deploy: []string{"*"}})
	e.srv.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return &apitype.WhoIsResponse{
			Node:        &tailcfg.Node{ComputedName: "laptop"},
			UserProfile: &tailcfg.UserProfile{LoginName: "alice@example.com"},
			CapMap:      tailcfg.PeerCapMap{testCap: {tailcfg.RawMessage(b)}},
		}, nil
	}
	ts := httptest.NewServer(e.api)
	defer ts.Close()

	dir := t.TempDir()
	big := make([]byte, 4<<20) // larger than the server drains before closing
	rand.Read(big)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644)

	_, err := client.Deploy(context.Background(), ts.URL, "docs", dir, client.Source{})
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), managedMsg) {
		t.Fatalf("Deploy error = %v, want 409 %q", err, managedMsg)
	}
	if err := client.Delete(context.Background(), ts.URL, "docs"); err == nil || !strings.Contains(err.Error(), managedMsg) {
		t.Fatalf("Delete error = %v, want %q", err, managedMsg)
	}
}
