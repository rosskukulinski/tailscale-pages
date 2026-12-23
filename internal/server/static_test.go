package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/rosskukulinski/tailscale-pages/internal/archive"
	"github.com/rosskukulinski/tailscale-pages/internal/store"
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
	h := siteHandler(st, "docs")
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
	h := siteHandler(st, "docs")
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
	h := siteHandler(st, "docs")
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
