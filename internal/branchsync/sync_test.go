package branchsync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rosskukulinski/tspages/internal/store"
)

// fakeGitHub stands in for the GitHub REST API: one repo, one branch.
type fakeGitHub struct {
	t *testing.T

	mu        sync.Mutex
	sha       string
	files     map[string]string // tarball contents, paths relative to the repo root
	branchGET int
	notMod    int
	tarGET    int
	auth      []string
}

func (f *fakeGitHub) set(sha string, files map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sha, f.files = sha, files
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	switch {
	case r.URL.Path == "/repos/o/r/branches/gh-pages":
		f.branchGET++
		etag := `"` + f.sha + `"`
		if r.Header.Get("If-None-Match") == etag {
			f.notMod++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		fmt.Fprintf(w, `{"name":"gh-pages","commit":{"sha":%q,"html_url":"https://github.com/o/r/commit/%s"}}`, f.sha, f.sha)
	case r.URL.Path == "/repos/o/r/tarball/"+f.sha:
		f.tarGET++
		w.Write(githubTarball(f.t, "o-r-"+f.sha[:7], f.files))
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

func (f *fakeGitHub) counts() (branch, notMod, tarball int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.branchGET, f.notMod, f.tarGET
}

// githubTarball builds a tarball shaped like GitHub's: a pax global header,
// then everything under a single top-level directory.
func githubTarball(t *testing.T, top string, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "sha"}}))
	must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755}))
	for name, body := range files {
		must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: top + "/" + name, Mode: 0o644, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		must(err)
	}
	must(tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: top + "/link", Linkname: "/etc/passwd"}))
	must(tw.Close())
	must(gz.Close())
	return buf.Bytes()
}

const (
	sha1 = "1111111111111111111111111111111111111111"
	sha2 = "2222222222222222222222222222222222222222"
)

func setup(t *testing.T, site Site) (*fakeGitHub, *Syncer, *[]string) {
	gh := &fakeGitHub{t: t}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	var deployed []string
	s := &Syncer{
		Store: &store.Store{Root: t.TempDir()},
		Sites: []Site{site},
		API:   srv.URL,
		Token: "tok",
	}
	s.Deployed = func(name, id string, meta *store.Meta) {
		// The server records id and meta in the audit log.
		if live, err := s.Store.Current(name); err != nil || filepath.Base(live) != id {
			t.Errorf("Deployed(%s, %q): live deployment is %q, %v", name, id, live, err)
		}
		if meta == nil || meta.DeployedBy != DeployedBy || !validSHA(meta.Commit) {
			t.Errorf("Deployed(%s): meta %+v", name, meta)
		}
		deployed = append(deployed, name)
	}
	return gh, s, &deployed
}

func readLive(t *testing.T, st *store.Store, site, file string) string {
	t.Helper()
	dir, err := st.Current(site)
	if err != nil {
		t.Fatalf("current %s: %v", site, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPollDeploysAndUsesETag(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"index.html": "v1", "css/a.css": "a"})
	w := &watcher{s: s, site: s.Sites[0]}
	ctx := context.Background()

	if err := w.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "v1" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readLive(t, s.Store, "docs", "css/a.css"); got != "a" {
		t.Fatalf("css/a.css = %q", got)
	}
	dir, _ := s.Store.Current("docs")
	if _, err := os.Lstat(filepath.Join(dir, "link")); err == nil {
		t.Fatal("symlink from tarball was deployed")
	}
	if e, ok := s.Store.Manifest(dir).File("css/a.css"); !ok || e.SHA256 == "" {
		t.Fatalf("branch deploy has no manifest entry for css/a.css: %+v", e)
	}
	sites, _ := s.Store.Sites()
	m := sites[0].Meta
	if m == nil || m.Commit != sha1 || m.Ref != "refs/heads/gh-pages" || m.SourceURL != "https://github.com/o/r" || m.DeployedBy != DeployedBy {
		t.Fatalf("meta = %+v", m)
	}
	if len(*deployed) != 1 || (*deployed)[0] != "docs" {
		t.Fatalf("deployed callback = %v", *deployed)
	}

	// Unchanged branch: a conditional request, answered 304, no download.
	if err := w.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if b, nm, tb := gh.counts(); b != 2 || nm != 1 || tb != 1 {
		t.Fatalf("branch=%d notModified=%d tarball=%d", b, nm, tb)
	}

	// New head: deployed.
	gh.set(sha2, map[string]string{"index.html": "v2"})
	if err := w.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "v2" {
		t.Fatalf("index.html = %q", got)
	}
	if len(*deployed) != 2 {
		t.Fatalf("deployed callback = %v", *deployed)
	}

	for _, a := range gh.auth {
		if a != "Bearer tok" {
			t.Fatalf("Authorization = %q", a)
		}
	}
}

func TestLiveSHANotRedeployedAfterRestart(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"index.html": "v1"})
	if err := (&watcher{s: s, site: s.Sites[0]}).poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A fresh watcher (as after a restart) has no ETag, but the stored
	// Meta says sha1 is already live.
	w := &watcher{s: s, site: s.Sites[0]}
	if err := w.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, tb := gh.counts(); tb != 1 {
		t.Fatalf("tarball downloaded %d times, want 1", tb)
	}
	if len(*deployed) != 1 {
		t.Fatalf("deployed callback = %v", *deployed)
	}
	if w.etag == "" {
		t.Fatal("ETag not kept for an already-live head")
	}
}

// A rollback pins a branch-managed site: the poller doesn't redeploy the
// head it already deployed, even after a restart, until the head moves.
func TestRollbackPinsUntilHeadMoves(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	ctx := context.Background()
	w := &watcher{s: s, site: s.Sites[0]}
	gh.set(sha1, map[string]string{"index.html": "v1"})
	if err := w.poll(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // IDs have millisecond resolution
	gh.set(sha2, map[string]string{"index.html": "v2"})
	if err := w.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Rollback("docs", ""); err != nil {
		t.Fatal(err)
	}

	if err := w.poll(ctx); err != nil { // same process: cached ETag
		t.Fatal(err)
	}
	restarted := &watcher{s: s, site: s.Sites[0]} // no ETag
	if err := restarted.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "v1" {
		t.Fatalf("after rollback and restart, index.html = %q, want v1", got)
	}
	if len(*deployed) != 2 {
		t.Fatalf("deployed callback = %v", *deployed)
	}

	const sha3 = "3333333333333333333333333333333333333333"
	time.Sleep(2 * time.Millisecond)
	gh.set(sha3, map[string]string{"index.html": "v3"})
	if err := restarted.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "v3" {
		t.Fatalf("after the head moved, index.html = %q, want v3", got)
	}
}

// Changing only the path redeploys the same head, and the path is recorded.
func TestPathChangeRedeploys(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	ctx := context.Background()
	gh.set(sha1, map[string]string{"index.html": "root", "out/index.html": "sub"})
	if err := (&watcher{s: s, site: s.Sites[0]}).poll(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	s.Sites[0].Path = "out" // edited sites.yaml, then restarted
	if err := (&watcher{s: s, site: s.Sites[0]}).poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "sub" {
		t.Fatalf("index.html = %q, want sub", got)
	}
	sites, _ := s.Store.Sites()
	if m := sites[0].Meta; m == nil || m.Path != "out" || m.Commit != sha1 {
		t.Fatalf("meta = %+v", m)
	}
	if len(*deployed) != 2 {
		t.Fatalf("deployed callback = %v", *deployed)
	}
}

func TestSubdirectory(t *testing.T) {
	gh, s, _ := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages", Path: "site/out"})
	gh.set(sha1, map[string]string{
		"README.md":              "readme",
		"index.html":             "root",
		"site/out/index.html":    "sub",
		"site/out/img/x.png":     "png",
		"site/outside/evil.html": "no",
	})
	if err := (&watcher{s: s, site: s.Sites[0]}).poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "sub" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readLive(t, s.Store, "docs", "img/x.png"); got != "png" {
		t.Fatalf("img/x.png = %q", got)
	}
	dir, _ := s.Store.Current("docs")
	for _, f := range []string{"README.md", "evil.html", "site"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s deployed from outside the subdirectory", f)
		}
	}
}

func TestFailuresRetry(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"readme.txt": "no index"})
	w := &watcher{s: s, site: s.Sites[0]}
	if err := w.poll(context.Background()); err == nil || !strings.Contains(err.Error(), "index.html") {
		t.Fatalf("err = %v, want missing index.html", err)
	}
	if w.etag != "" || len(*deployed) != 0 {
		t.Fatal("failed deploy recorded as done")
	}
	gh.set(sha1, map[string]string{"index.html": "fixed"}) // same sha, e.g. a transient failure
	if err := w.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readLive(t, s.Store, "docs", "index.html"); got != "fixed" {
		t.Fatalf("index.html = %q", got)
	}
}

func TestSizeLimit(t *testing.T) {
	gh, s, _ := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	s.MaxBytes = 64
	gh.set(sha1, map[string]string{"index.html": strings.Repeat("random-ish data ", 1000) + fmt.Sprint(time.Now().UnixNano())})
	err := (&watcher{s: s, site: s.Sites[0]}).poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("err = %v, want size limit", err)
	}
	if _, err := s.Store.Current("docs"); err == nil {
		t.Fatal("oversized tarball deployed")
	}
}

func TestRunIsolatesSitesAndStops(t *testing.T) {
	gh, s, _ := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"index.html": "v1"})
	s.Sites = append(s.Sites, Site{Site: "missing", Repo: "o/missing", Branch: "main"})
	s.Interval = 10 * time.Millisecond
	var mu sync.Mutex
	got := map[string]bool{}
	s.Deployed = func(name, _ string, _ *store.Meta) { mu.Lock(); got[name] = true; mu.Unlock() }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		ok := got["docs"]
		mu.Unlock()
		if ok {
			break
		}
		select {
		case <-deadline:
			t.Fatal("docs never deployed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestParseConfig(t *testing.T) {
	sites, err := ParseConfig([]byte(`
sites:
  - site: docs
    repo: octo-org/docs.site
    branch: gh-pages
  - site: blog
    repo: o/blog
    branch: release/v1
    path: /public/
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(sites) != 2 || sites[1].Path != "public" || sites[0].Path != "" || sites[1].Branch != "release/v1" {
		t.Fatalf("sites = %+v", sites)
	}
	if s, err := ParseConfig(nil); err != nil || len(s) != 0 {
		t.Fatalf("empty config: %v %v", s, err)
	}

	bad := map[string]string{
		"bad site name": "sites: [{site: Docs, repo: o/r, branch: main}]",
		"missing repo":  "sites: [{site: docs, branch: main}]",
		"repo no owner": "sites: [{site: docs, repo: r, branch: main}]",
		"repo too deep": "sites: [{site: docs, repo: o/r/x, branch: main}]",
		"no branch":     "sites: [{site: docs, repo: o/r}]",
		"bad branch":    "sites: [{site: docs, repo: o/r, branch: 'a..b'}]",
		"path escapes":  "sites: [{site: docs, repo: o/r, branch: main, path: ../x}]",
		"path unclean":  "sites: [{site: docs, repo: o/r, branch: main, path: a/../../x}]",
		"duplicate":     "sites: [{site: docs, repo: o/r, branch: main}, {site: docs, repo: o/s, branch: main}]",
		"unknown key":   "sites: [{site: docs, repo: o/r, brnach: main}]",
		"not yaml list": "sites: docs",
	}
	for name, cfg := range bad {
		if _, err := ParseConfig([]byte(cfg)); err == nil {
			t.Errorf("%s: accepted %q", name, cfg)
		}
	}
}

func TestInvalidRulesRejected(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"index.html": "v1", "_redirects": "/a /b 999\n"})
	w := &watcher{s: s, site: s.Sites[0]}
	err := w.poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "deploying "+sha1[:7]+": deployment rejected: _redirects line 1: ") {
		t.Fatalf("err = %v, want the rejection with file and line", err)
	}
	if w.etag != "" || len(*deployed) != 0 {
		t.Fatal("rejected deploy recorded as done")
	}
	if _, err := s.Store.Current("docs"); err == nil {
		t.Fatal("invalid _redirects went live")
	}
}

// A new site past the store's site limit is refused before its tarball is
// downloaded, and deploys once there is room.
func TestSiteLimitRefusedBeforeDownload(t *testing.T) {
	gh, s, deployed := setup(t, Site{Site: "docs", Repo: "o/r", Branch: "gh-pages"})
	gh.set(sha1, map[string]string{"index.html": "v1"})
	var blog bytes.Buffer
	if err := rewrite(&blog, bytes.NewReader(githubTarball(t, "top", map[string]string{"index.html": "hi"})), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Deploy("blog", &blog, nil); err != nil {
		t.Fatal(err)
	}
	s.Store.MaxSites = 1

	w := &watcher{s: s, site: s.Sites[0]}
	if err := w.poll(context.Background()); !errors.Is(err, store.ErrSiteLimit) {
		t.Fatalf("poll = %v, want ErrSiteLimit", err)
	}
	if _, _, tb := gh.counts(); tb != 0 || len(*deployed) != 0 {
		t.Fatalf("%d tarball downloads, deployed %v; want none", tb, *deployed)
	}
	if err := s.Store.Delete("blog"); err != nil {
		t.Fatal(err)
	}
	if err := w.poll(context.Background()); err != nil || len(*deployed) != 1 {
		t.Fatalf("poll after a delete = %v, deployed %v", err, *deployed)
	}
}
