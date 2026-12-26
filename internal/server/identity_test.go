package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/archive"
	"github.com/rosskukulinski/tspages/internal/store"
)

// tarball is a deploy body for a site whose index.html is index.
func tarball(t *testing.T, index string) io.Reader {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := archive.Write(&buf, dir); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// whoIsResp is a WhoIs response for a node named node with the given tags
// (none: a user's device logged in as login) and grants of testCap.
func whoIsResp(login, node string, tags []string, grants ...string) *apitype.WhoIsResponse {
	cm := tailcfg.PeerCapMap{}
	for _, g := range grants {
		cm[testCap] = append(cm[testCap], tailcfg.RawMessage(g))
	}
	up := &tailcfg.UserProfile{LoginName: login}
	if len(tags) > 0 {
		// What the control plane reports as the owner of a tagged node.
		up = &tailcfg.UserProfile{LoginName: "tagged-devices"}
	}
	return &apitype.WhoIsResponse{
		Node:        &tailcfg.Node{ComputedName: node, Tags: tags},
		UserProfile: up,
		CapMap:      cm,
	}
}

func TestIdentityFromWhoIs(t *testing.T) {
	cases := []struct {
		name     string
		who      *apitype.WhoIsResponse
		wantName string
		wantJSON identity
	}{
		{
			name:     "user",
			who:      whoIsResp("alice@example.com", "alice-laptop", nil),
			wantName: "alice@example.com",
			wantJSON: identity{Login: "alice@example.com", Node: "alice-laptop"},
		},
		{
			name:     "one tag",
			who:      whoIsResp("", "alice-laptop", []string{"tag:ci"}),
			wantName: "tag:ci (alice-laptop)",
			wantJSON: identity{Node: "alice-laptop", Tagged: true, Tags: []string{"tag:ci"}},
		},
		{
			name:     "two tags",
			who:      whoIsResp("", "github-runner-1234", []string{"tag:ci", "tag:deploy"}),
			wantName: "tag:ci,tag:deploy (github-runner-1234)",
			wantJSON: identity{Node: "github-runner-1234", Tagged: true, Tags: []string{"tag:ci", "tag:deploy"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, err := identityFromWhoIs(c.who, testCap)
			if err != nil {
				t.Fatal(err)
			}
			if got := id.name(); got != c.wantName {
				t.Errorf("name() = %q, want %q", got, c.wantName)
			}

			// /api/whoami returns the same identity, tags included.
			srv := New(Config{Store: &store.Store{Root: t.TempDir()}, Capability: testCap})
			srv.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) { return c.who, nil }
			rec := httptest.NewRecorder()
			srv.controlHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/whoami", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("whoami: %d %s", rec.Code, rec.Body)
			}
			var got identity
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Login != c.wantJSON.Login || got.Node != c.wantJSON.Node || got.Tagged != c.wantJSON.Tagged || !slices.Equal(got.Tags, c.wantJSON.Tags) {
				t.Errorf("whoami = %s, want %+v", rec.Body, c.wantJSON)
			}
			if c.wantJSON.Tagged && !strings.Contains(rec.Body.String(), `"tags": [`) {
				t.Errorf("whoami has no tags field: %s", rec.Body)
			}
		})
	}
}

// captureLog sends the standard logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &buf
}

func TestTaggedDeployerRecordedByTag(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	srv := New(Config{Store: st, StateDir: t.TempDir(), ControlHost: "pages", Capability: testCap, MaxUpload: 1 << 20})
	srv.startNode = newFakeStarter().start
	srv.ctx = t.Context()
	srv.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return whoIsResp("", "alice-laptop", []string{"tag:ci"}, `{"deploy":["docs"]}`), nil
	}
	logs := captureLog(t)

	rec := httptest.NewRecorder()
	srv.controlHandler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/sites/docs/deploy", tarball(t, "hi")))
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
	const want = "tag:ci (alice-laptop)"
	if !strings.Contains(logs.String(), "by="+want) {
		t.Errorf("log does not record %q:\n%s", want, logs)
	}
	deps, err := st.Deployments("docs")
	if err != nil || len(deps) != 1 || deps[0].Meta == nil || deps[0].Meta.DeployedBy != want {
		t.Errorf("deployed_by: %+v %v", deps, err)
	}
	entries, _, err := srv.audit.Read("docs", 10)
	if err != nil || len(entries) != 1 || entries[0].By != want {
		t.Errorf("audit: %+v %v", entries, err)
	}
}

func TestRefusedRequestsAreLogged(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deploySite(t, st, "docs", "hello")
	srv := New(Config{Store: st, StateDir: t.TempDir(), ControlHost: "pages", Capability: testCap})
	srv.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return whoIsResp("", "runner", []string{"tag:ci"}, `{"deploy":["blog"]}`), nil
	}
	h := srv.controlHandler()
	logs := captureLog(t)

	cases := []struct{ method, path, action string }{
		{"POST", "/api/sites/docs/deploy", "deploy"},
		{"POST", "/api/sites/docs/rollback", "rollback"},
		{"DELETE", "/api/sites/docs", "delete"},
		{"POST", "/api/sites/docs/publish", "publish"},
		{"POST", "/api/sites/docs/unpublish", "unpublish"},
	}
	for _, c := range cases {
		logs.Reset()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader("")))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", c.action, rec.Code)
		}
		want := "denied action=" + c.action + " site=docs by=tag:ci (runner): "
		if !strings.HasPrefix(logs.String(), want) {
			t.Errorf("%s: log = %q, want prefix %q", c.action, logs, want)
		}
	}
	// Refusals never reach the audit log.
	if entries, _, _ := srv.audit.Read("", 100); len(entries) != 0 {
		t.Errorf("audit log has refusals: %+v", entries)
	}
}
