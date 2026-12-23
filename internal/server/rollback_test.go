package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rosskukulinski/tailscale-pages/internal/archive"
	"github.com/rosskukulinski/tailscale-pages/internal/store"
)

func deploySite(t *testing.T, st *store.Store, name, index string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := archive.Write(&buf, dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // IDs have millisecond resolution
	id, err := st.Deploy(name, &buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestRollbackSwitchesServedContent checks that a running site handler
// serves the rolled-back deployment without a restart.
func TestRollbackSwitchesServedContent(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	v1 := deploySite(t, st, "docs", "version one")
	deploySite(t, st, "docs", "version two")

	site := httptest.NewServer(siteHandler(st, "docs"))
	defer site.Close()
	if _, body := get(t, site.URL+"/"); body != "version two" {
		t.Fatalf("before rollback: %q", body)
	}

	id, err := st.Rollback("docs", "")
	if err != nil || id != v1 {
		t.Fatalf("Rollback = %q, %v; want %q", id, err, v1)
	}
	if _, body := get(t, site.URL+"/"); body != "version one" {
		t.Fatalf("after rollback: %q", body)
	}
}

func TestDeploymentsEndpoint(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	v1 := deploySite(t, st, "docs", "one")
	v2 := deploySite(t, st, "docs", "two")
	ctrl := httptest.NewServer(New(Config{Store: st}).controlHandler())
	defer ctrl.Close()

	code, body := get(t, ctrl.URL+"/api/sites/docs/deployments")
	if code != http.StatusOK {
		t.Fatalf("code %d: %s", code, body)
	}
	var deps []store.Deployment
	if err := json.Unmarshal([]byte(body), &deps); err != nil {
		t.Fatal(err)
	}
	if len(deps) != 2 || deps[0].ID != v2 || !deps[0].Current || deps[1].ID != v1 || deps[1].Current {
		t.Fatalf("unexpected deployments %+v", deps)
	}

	if code, _ := get(t, ctrl.URL+"/api/sites/nosuch/deployments"); code != http.StatusNotFound {
		t.Fatalf("missing site: code %d, want 404", code)
	}
}
