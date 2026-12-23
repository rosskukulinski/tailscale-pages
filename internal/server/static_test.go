package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/rosskukulinski/tspages/internal/archive"
	"github.com/rosskukulinski/tspages/internal/rules"
	"github.com/rosskukulinski/tspages/internal/store"
)

func TestServeStatic(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":      {Data: []byte("home")},
		"about.html":      {Data: []byte("about")},
		"blog/index.html": {Data: []byte("blog")},
		"404.html":        {Data: []byte("custom 404")},
	}
	cases := []struct {
		path, body string
		code       int
	}{
		{"/", "home", 200},
		{"/about", "about", 200},
		{"/about.html", "about", 200},
		{"/blog/", "blog", 200},
		{"/blog", "", 301},
		{"/missing", "custom 404", 404},
		{"/../../etc/passwd", "custom 404", 404},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		serveStatic(rec, httptest.NewRequest(http.MethodGet, c.path, nil), fsys, nil)
		if rec.Code != c.code {
			t.Errorf("%s: code %d, want %d", c.path, rec.Code, c.code)
		}
		if c.body != "" && !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s: body %q, want %q", c.path, rec.Body.String(), c.body)
		}
	}
}

// TestServeStaticDirRedirect checks the trailing-slash redirect for
// directories: it is built from the cleaned path, so a request path
// starting with // can't make it name another host (#36).
func TestServeStaticDirRedirect(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":                {Data: []byte("home")},
		"blog/index.html":           {Data: []byte("blog")},
		"a b/index.html":            {Data: []byte("space")},
		"\\evil.example/index.html": {Data: []byte("backslash")},
		"404.html":                  {Data: []byte("custom 404")},
	}
	cases := []struct{ path, want string }{
		{"/blog", "/blog/"},
		{"/blog?x=1", "/blog/?x=1"},
		{"/a%20b", "/a%20b/"},
		{"//evil.example/%2f..", "/"},
		{"//evil.example/..", "/"},
		{"//evil.example/%2f../blog", "/blog/"},
		{"//evil.example/%2f..?x=1", "/?x=1"},
		{"///evil.example/%2f..", "/"},
		{"/%5Cevil.example", "/%5Cevil.example/"},
		{"/.//evil.example/..", "/"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		serveStatic(rec, httptest.NewRequest(http.MethodGet, c.path, nil), fsys, nil)
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusMovedPermanently || loc != c.want {
			t.Errorf("%s: %d Location %q, want 301 %q", c.path, rec.Code, loc, c.want)
		}
		checkLocalLocation(t, c.path, loc)
	}

	// Not-found responses under such paths serve 404.html, with no Location.
	for _, p := range []string{"//evil.example/%2f../missing", "//evil.example/missing", "//evil.example/"} {
		rec := httptest.NewRecorder()
		serveStatic(rec, httptest.NewRequest(http.MethodGet, p, nil), fsys, nil)
		if rec.Code != 404 || rec.Body.String() != "custom 404" || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q Location %q", p, rec.Code, rec.Body.String(), rec.Header().Get("Location"))
		}
	}
}

// checkLocalLocation fails unless loc is a path on this site: exactly "/",
// or one "/" followed by something other than "/" or "\\".
func checkLocalLocation(t *testing.T, req, loc string) {
	t.Helper()
	if loc == "/" || strings.HasPrefix(loc, "/?") {
		return
	}
	if len(loc) < 2 || loc[0] != '/' || loc[1] == '/' || loc[1] == '\\' {
		t.Errorf("%s: Location %q is not a local path", req, loc)
	}
	if u, err := url.Parse(loc); err != nil || u.Host != "" || u.Scheme != "" {
		t.Errorf("%s: Location %q names a host", req, loc)
	}
}

// deployFiles deploys files as a new deployment of site docs.
func deployFiles(t *testing.T, st *store.Store, files map[string]string) string {
	t.Helper()
	src := t.TempDir()
	for name, body := range files {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := archive.Write(&buf, src); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // IDs have millisecond resolution
	id, err := st.Deploy("docs", &buf, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func serveGet(h http.Handler, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestServeGzipAndETag(t *testing.T) {
	js := strings.Repeat("console.log('hello');\n", 100)
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html":               js,
		"assets/index-B1x_3kL9.js": js,
		"small.txt":                "tiny",
	})
	h := siteHandler(st, "docs", nil)
	sum := sha256.Sum256([]byte(js))
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	gzETag := `"` + hex.EncodeToString(sum[:]) + `-gzip"`
	const js1 = "/assets/index-B1x_3kL9.js"

	// gzip when accepted.
	rec := serveGet(h, js1, "Accept-Encoding", "br, gzip, deflate")
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip: code %d, Content-Encoding %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != js {
		t.Fatal("gzip body doesn't decompress to the file")
	}
	for k, want := range map[string]string{
		"Vary":          "Accept-Encoding",
		"ETag":          gzETag,
		"Content-Type":  "text/javascript; charset=utf-8",
		"Cache-Control": "public, max-age=31536000, immutable",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("gzip: %s = %q, want %q", k, got, want)
		}
	}

	// Identity when gzip isn't accepted.
	for _, ae := range []string{"", "identity", "gzip;q=0", "br"} {
		rec := serveGet(h, js1, "Accept-Encoding", ae)
		if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != js {
			t.Errorf("Accept-Encoding %q: got encoded response", ae)
		}
		if rec.Header().Get("ETag") != etag || rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("Accept-Encoding %q: ETag %q Vary %q", ae, rec.Header().Get("ETag"), rec.Header().Get("Vary"))
		}
	}

	// Range requests get byte ranges of the identity file.
	rec = serveGet(h, js1, "Accept-Encoding", "gzip", "Range", "bytes=0-6")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "console" || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("range: code %d, body %q, Content-Encoding %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Encoding"))
	}

	// Conditional requests.
	if rec := serveGet(h, js1, "If-None-Match", etag); rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match identity: code %d, want 304", rec.Code)
	}
	if rec := serveGet(h, js1, "Accept-Encoding", "gzip", "If-None-Match", gzETag); rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match gzip: code %d, want 304", rec.Code)
	}
	if rec := serveGet(h, js1, "If-None-Match", `"other"`); rec.Code != 200 {
		t.Errorf("If-None-Match other: code %d, want 200", rec.Code)
	}

	// HTML revalidates; small files aren't compressed.
	rec = serveGet(h, "/", "Accept-Encoding", "gzip")
	if rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("/: Cache-Control %q, Content-Encoding %q", rec.Header().Get("Cache-Control"), rec.Header().Get("Content-Encoding"))
	}
	rec = serveGet(h, "/small.txt", "Accept-Encoding", "gzip")
	if rec.Body.String() != "tiny" || rec.Header().Get("Vary") != "" || rec.Header().Get("ETag") == "" {
		t.Errorf("small.txt: body %q, Vary %q, ETag %q", rec.Body.String(), rec.Header().Get("Vary"), rec.Header().Get("ETag"))
	}
}

func TestServeDeploymentWithoutManifest(t *testing.T) {
	js := strings.Repeat("console.log('hello');\n", 100)
	st := &store.Store{Root: t.TempDir()}
	id := deployFiles(t, st, map[string]string{"index.html": "home", "app-1a2b3c4d.js": js})
	// Deployments made before manifests have no assets directory.
	if err := os.RemoveAll(filepath.Join(st.Root, "sites/docs/assets", id)); err != nil {
		t.Fatal(err)
	}
	h := siteHandler(st, "docs", nil)
	rec := serveGet(h, "/app-1a2b3c4d.js", "Accept-Encoding", "gzip")
	if rec.Code != 200 || rec.Body.String() != js {
		t.Fatalf("code %d", rec.Code)
	}
	for k, want := range map[string]string{
		"Content-Encoding": "", "ETag": "", "Vary": "",
		"Cache-Control": "public, max-age=31536000, immutable",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if rec := serveGet(h, "/"); rec.Code != 200 || rec.Body.String() != "home" {
		t.Errorf("/: code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestServeAfterRollback(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	one := strings.Repeat("version one\n", 200)
	two := strings.Repeat("version two\n", 200)
	v1 := deployFiles(t, st, map[string]string{"index.html": one})
	deployFiles(t, st, map[string]string{"index.html": two})
	h := siteHandler(st, "docs", nil)
	etag := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return `"` + hex.EncodeToString(sum[:]) + `-gzip"`
	}
	check := func(want string) {
		t.Helper()
		rec := serveGet(h, "/", "Accept-Encoding", "gzip")
		zr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(zr); string(b) != want {
			t.Errorf("body = %.20q, want %.20q", b, want)
		}
		if got := rec.Header().Get("ETag"); got != etag(want) {
			t.Errorf("ETag = %s, want %s", got, etag(want))
		}
	}
	check(two)
	if _, err := st.Rollback("docs", v1); err != nil {
		t.Fatal(err)
	}
	check(one) // the rolled-back deployment's manifest and gzip copy
}

func TestCacheControl(t *testing.T) {
	const immutable = "public, max-age=31536000, immutable"
	for name, want := range map[string]string{
		"index.html":                  "no-cache",
		"assets/index-B1x_3kL9.html":  "no-cache",
		"assets/index-B1x_3kL9.js":    immutable, // Vite
		"assets/index-B-x_3kL9.css":   immutable, // base64url hash with a dash
		"main-3f2a1b4c5d6e7f80.js":    immutable, // webpack contenthash
		"fonts/inter-a1b2c3d4.woff2":  immutable,
		"app.js":                      "no-cache",
		"my-long-filename.js":         "no-cache", // no digit
		"fonts/Roboto-BoldItalic.ttf": "no-cache",
		"jquery-3.7.1.min.js":         "no-cache", // dots, not a hash
		"logo-1234567.png":            "no-cache", // too short
		"-12345678.js":                "no-cache", // no name
	} {
		if got := cacheControl(name); got != want {
			t.Errorf("cacheControl(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for ae, want := range map[string]bool{
		"":                   false,
		"gzip":               true,
		"GZIP":               true,
		"br, gzip;q=0.8":     true,
		"gzip;q=0":           false,
		"gzip; q=0.0":        false,
		"x-gzip":             true,
		"*":                  true,
		"*;q=0":              false,
		"gzip;q=0, *":        false,
		"identity":           false,
		"deflate, br":        false,
		"gzip;q=invalid, br": false,
	} {
		if got := acceptsGzip(ae); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", ae, got, want)
		}
	}
}

func TestServeRedirectsAndHeaders(t *testing.T) {
	js := strings.Repeat("console.log('hello');\n", 100)
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html":             "home",
		"404.html":               "custom 404",
		"new.html":               "new page",
		"app/index.html":         "spa shell",
		"docs/index.html":        "docs index",
		"assets/app-1a2b3c4d.js": js,
		"_redirects": `
/old            /new          301
/new            /never
/temp           /new
/ext/*          https://example.com/:splat 308
/app/*          /app/index.html 200
/docs-alias     /docs 200
/escape/*       /../../:splat 200
/open/*         /:splat
/hidden         /_redirects 200
`,
		"_headers": `
/*
  X-Frame-Options: DENY
  ! X-Powered-By
/assets/*
  Cache-Control: public, max-age=60
/new
  Cache-Control: no-store
  ! ETag
/app/*
  X-App: yes
/missing
  X-Missing: yes
`,
	})
	h := siteHandler(st, "docs", nil)

	// Redirects run before files, and carry no _headers.
	rec := serveGet(h, "/old?x=1")
	if rec.Code != 301 || rec.Header().Get("Location") != "/new?x=1" || rec.Header().Get("X-Frame-Options") != "" {
		t.Errorf("/old: %d Location %q X-Frame-Options %q", rec.Code, rec.Header().Get("Location"), rec.Header().Get("X-Frame-Options"))
	}
	if rec := serveGet(h, "/temp"); rec.Code != 302 || rec.Header().Get("Location") != "/new" {
		t.Errorf("/temp: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := serveGet(h, "/ext/a/b"); rec.Code != 308 || rec.Header().Get("Location") != "https://example.com/a/b" {
		t.Errorf("/ext: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Redirects apply even where a file exists (new.html).
	if rec := serveGet(h, "/new"); rec.Code != 302 || rec.Header().Get("Location") != "/never" {
		t.Errorf("/new: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Placeholders never make the Location protocol-relative.
	if rec := serveGet(h, "/open/%5C%5Cevil.example"); rec.Header().Get("Location") != "/%5C%5Cevil.example" {
		t.Errorf("backslash open redirect: Location %q", rec.Header().Get("Location"))
	}
	if rec := serveGet(h, "/open/%2F%2Fevil.example"); rec.Header().Get("Location") != "/evil.example" {
		t.Errorf("encoded open redirect: Location %q", rec.Header().Get("Location"))
	}
	// Rules match the cleaned path, so a // prefix on the request can't
	// reach the Location either (#36).
	for _, c := range []struct{ path, want string }{
		{"//evil.example/%2f../old", "/new"},
		{"//evil.example/%2f../old?x=1", "/new?x=1"},
		{"//evil.example/../temp", "/new"},
		{"/open//evil.example", "/evil.example"},
		{"/open/%2F%5Cevil.example", "/%5Cevil.example"},
		{"//evil.example/%2f../open/%2F%2F%2Fevil.example", "/evil.example"},
	} {
		rec := serveGet(h, c.path)
		loc := rec.Header().Get("Location")
		if rec.Code/100 != 3 || loc != c.want {
			t.Errorf("%s: %d Location %q, want %q", c.path, rec.Code, loc, c.want)
		}
		checkLocalLocation(t, c.path, loc)
	}
	if rec := serveGet(h, "//evil.example/%2f../missing"); rec.Code != 404 || rec.Body.String() != "custom 404" || rec.Header().Get("Location") != "" {
		t.Errorf("404 under //: %d %q Location %q", rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}

	// Rewrites serve another file with a 200, and _headers by request path.
	rec = serveGet(h, "/app/settings/profile")
	if rec.Code != 200 || rec.Body.String() != "spa shell" || rec.Header().Get("X-App") != "yes" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("rewrite: %d %q X-App %q", rec.Code, rec.Body.String(), rec.Header().Get("X-App"))
	}
	if rec := serveGet(h, "/docs-alias"); rec.Code != 200 || rec.Body.String() != "docs index" {
		t.Errorf("rewrite to a directory: %d %q", rec.Code, rec.Body.String())
	}
	// Rewrites can't leave the site tree, or serve the rules files.
	if rec := serveGet(h, "/escape/etc/passwd"); rec.Code != 404 || rec.Body.String() != "custom 404" {
		t.Errorf("rewrite traversal: %d %q", rec.Code, rec.Body.String())
	}
	if rec := serveGet(h, "/hidden"); rec.Code != 404 {
		t.Errorf("rewrite to _redirects: %d %q", rec.Code, rec.Body.String())
	}

	// The rules files are never served.
	for _, p := range []string{"/_headers", "/_redirects", "/./_headers", "/x/../_redirects"} {
		if rec := serveGet(h, p); rec.Code != 404 || rec.Body.String() != "custom 404" {
			t.Errorf("%s: %d %q", p, rec.Code, rec.Body.String())
		}
	}

	// _headers override the default Cache-Control and can remove headers.
	rec = serveGet(h, "/assets/app-1a2b3c4d.js", "Accept-Encoding", "gzip")
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("assets: Cache-Control %q", got)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("ETag") == "" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("assets: lost defaults: %v", rec.Header())
	}
	rec = serveGet(h, "/")
	if rec.Body.String() != "home" || rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("/: %q %v", rec.Body.String(), rec.Header())
	}
	// Headers apply to not-found responses too.
	rec = serveGet(h, "/missing")
	if rec.Code != 404 || rec.Header().Get("X-Missing") != "yes" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("/missing: %d %v", rec.Code, rec.Header())
	}
}

func TestServeHeadersUnsetETag(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html": "home",
		"page.html":  "page",
		"_headers":   "/page\n  Cache-Control: no-store\n  ! ETag\n",
	})
	h := siteHandler(st, "docs", nil)
	rec := serveGet(h, "/page")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("ETag") != "" {
		t.Errorf("/page: %d %v", rec.Code, rec.Header())
	}
	if rec := serveGet(h, "/"); rec.Header().Get("ETag") == "" {
		t.Error("/: ETag removed outside the rule")
	}
}

// TestServeRulesFollowCurrentDeployment checks that rules follow rollbacks,
// and that deployments made before rules existed have none (though their
// _redirects file is no longer served).
func TestServeRulesFollowCurrentDeployment(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	v1 := deployFiles(t, st, map[string]string{"index.html": "v1", "_redirects": "/a /one\n"})
	v2 := deployFiles(t, st, map[string]string{"index.html": "v2", "_redirects": "/a /two\n"})
	h := siteHandler(st, "docs", nil)
	if rec := serveGet(h, "/a"); rec.Header().Get("Location") != "/two" {
		t.Fatalf("v2: Location %q", rec.Header().Get("Location"))
	}
	if _, err := st.Rollback("docs", v1); err != nil {
		t.Fatal(err)
	}
	if rec := serveGet(h, "/a"); rec.Header().Get("Location") != "/one" {
		t.Fatalf("after rollback: Location %q", rec.Header().Get("Location"))
	}

	// A deployment without manifest rules (made before this feature) has
	// none, even with a _redirects file in its tree.
	if _, err := st.Rollback("docs", v2); err != nil {
		t.Fatal(err)
	}
	mf := filepath.Join(st.Root, "sites/docs/assets", v2, "manifest.json")
	b, err := os.ReadFile(mf)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "rules")
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mf, b, 0o644); err != nil {
		t.Fatal(err)
	}
	h = siteHandler(&store.Store{Root: st.Root}, "docs", nil) // fresh manifest cache
	if rec := serveGet(h, "/a"); rec.Code != 404 {
		t.Errorf("old deployment: /a %d, want 404 (no rules)", rec.Code)
	}
	if rec := serveGet(h, "/_redirects"); rec.Code != 404 {
		t.Errorf("old deployment: /_redirects %d", rec.Code)
	}
}

// TestServeStaticPathLimit checks that paths over rules.MaxPathLen get 414
// before any rule runs, and that one at the limit is served as before (#43).
func TestServeStaticPathLimit(t *testing.T) {
	st := &store.Store{Root: t.TempDir()}
	deployFiles(t, st, map[string]string{
		"index.html": "home",
		"404.html":   "custom 404",
		"_redirects": "/*.old /gone 301\n",
		"_headers":   "/*\n  X-Frame-Options: DENY\n",
	})
	h := siteHandler(st, "docs", nil)
	at := "/" + strings.Repeat("a", rules.MaxPathLen-1)
	if rec := serveGet(h, at); rec.Code != 404 || rec.Body.String() != "custom 404" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("%d-byte path: %d %q %v", len(at), rec.Code, rec.Body.String(), rec.Header())
	}
	if rec := serveGet(h, at[:len(at)-4]+".old"); rec.Code != 301 || rec.Header().Get("Location") != "/gone" {
		t.Errorf("%d-byte path matching a rule: %d %q", len(at), rec.Code, rec.Header().Get("Location"))
	}
	over := at + "a"
	for _, p := range []string{over, over[:len(over)-4] + ".old", "/" + strings.Repeat("%61", rules.MaxPathLen)} {
		rec := serveGet(h, p)
		if rec.Code != http.StatusRequestURITooLong || rec.Header().Get("Location") != "" || rec.Header().Get("X-Frame-Options") != "" {
			t.Errorf("path of %d bytes: %d Location %q %v", len(p), rec.Code, rec.Header().Get("Location"), rec.Header())
		}
	}
}
