package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
)

func mustRules(t *testing.T, redirects, headers string) *Rules {
	t.Helper()
	fsys := fstest.MapFS{}
	if redirects != "" {
		fsys[RedirectsFile] = &fstest.MapFile{Data: []byte(redirects)}
	}
	if headers != "" {
		fsys[HeadersFile] = &fstest.MapFile{Data: []byte(headers)}
	}
	r, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	// Round-trip through JSON, as the manifest stores them.
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var out *Rules
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if err := out.Compile(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestParseRedirectsValid(t *testing.T) {
	src := "\xef\xbb\xbf# comment\r\n" +
		"\n" +
		"/old /new\r\n" +
		"  /indented   /fine   301  \n" +
		"/blog/:year/:slug /posts/:year/:slug 308\n" +
		"/docs/* /v2/:splat 307\n" +
		"/app/* /app/index.html 200\n" +
		"/ext https://example.com/path?x=1#top 301\n" +
		"/port http://example.com:8080/ 302\n"
	rs, err := ParseRedirects([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []Redirect{
		{From: "/old", To: "/new", Status: 302},
		{From: "/indented", To: "/fine", Status: 301},
		{From: "/blog/:year/:slug", To: "/posts/:year/:slug", Status: 308},
		{From: "/docs/*", To: "/v2/:splat", Status: 307},
		{From: "/app/*", To: "/app/index.html", Status: 200},
		{From: "/ext", To: "https://example.com/path?x=1#top", Status: 301},
		{From: "/port", To: "http://example.com:8080/", Status: 302},
	}
	if len(rs) != len(want) {
		t.Fatalf("got %d rules, want %d", len(rs), len(want))
	}
	for i := range want {
		if rs[i].From != want[i].From || rs[i].To != want[i].To || rs[i].Status != want[i].Status {
			t.Errorf("rule %d = %+v, want %+v", i, rs[i], want[i])
		}
	}
}

func TestParseRedirectsInvalid(t *testing.T) {
	for line, want := range map[string]string{
		"/only-one":                         "got 1 fields",
		"/a /b 301 extra":                   "got 4 fields",
		"/a /b 404":                         `unsupported status "404"`,
		"/a /b 303":                         `unsupported status "303"`,
		"/a /b 301!":                        `unsupported status "301!"`,
		"/a /b abc":                         `unsupported status "abc"`,
		"a /b":                              "must be a path starting with /",
		"https://x.example/a /b":            "only paths are supported",
		"/a?id=:id /b":                      "query strings and fragments",
		"/a/* /b/* 301x":                    "unsupported status",
		"/a/*/* /b":                         "only one *",
		"/a/:x/:x /b":                       "used twice",
		"/a/:splat /b":                      ":splat is reserved",
		"/a //evil.example":                 "single /",
		`/a /\evil.example`:                 "single /",
		"/a evil.example":                   "must be a path starting with / or an http(s):// URL",
		"/a javascript:alert(1)":            "must be a path starting with / or an http(s):// URL",
		"/a https://example.com/ 200":       "proxying to other origins isn't supported",
		"/a/:h https://:h.example.com/ 301": "placeholders aren't allowed in the host",
		"/a/* https://example.com:splat":    "placeholders aren't allowed in the host",
		"/a/* https://*/x":                  "placeholders aren't allowed in the host",
		"/a https:///nohost":                "no host",
		"/a /" + strings.Repeat("x", 1000):  "longer than 1000 bytes",
	} {
		_, err := ParseRedirects([]byte("/fine /ok\n" + line + "\n"))
		var errs *Errors
		if !errors.As(err, &errs) {
			t.Errorf("%q: err = %v, want *Errors", line, err)
			continue
		}
		if len(errs.List) != 1 || errs.List[0].Line != 2 || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want line 2 %q", line, err, want)
		}
		if !strings.HasPrefix(err.Error(), "_redirects line 2: ") {
			t.Errorf("%q: err = %q, want it to name the file and line", line, err)
		}
	}
}

func TestParseRedirectsLimits(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxRedirects; i++ {
		fmt.Fprintf(&b, "/a%d /b\n", i)
	}
	if _, err := ParseRedirects([]byte(b.String())); err != nil {
		t.Fatalf("%d rules: %v", MaxRedirects, err)
	}
	b.WriteString("/one-more /b\n")
	if _, err := ParseRedirects([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "more than 2100 redirects") {
		t.Fatalf("too many rules: err = %v", err)
	}

	// Errors are capped.
	_, err := ParseRedirects([]byte(strings.Repeat("bad\n", 25)))
	var errs *Errors
	if !errors.As(err, &errs) || len(errs.List) != maxReported || errs.Omitted != 15 || !strings.HasSuffix(err.Error(), "(and 15 more)") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadFileSize(t *testing.T) {
	big := strings.Repeat("# padding\n", MaxFileSize/10+1)
	_, err := Load(fstest.MapFS{HeadersFile: {Data: []byte(big)}})
	if err == nil || !strings.Contains(err.Error(), "_headers: file is") {
		t.Fatalf("err = %v", err)
	}
	r, err := Load(fstest.MapFS{"index.html": {Data: []byte("x")}})
	if r != nil || err != nil {
		t.Fatalf("no files: %v, %v", r, err)
	}
	r, err = Load(fstest.MapFS{RedirectsFile: {Data: []byte("# only comments\n")}})
	if r != nil || err != nil {
		t.Fatalf("only comments: %v, %v", r, err)
	}
	// Directories with the name are ignored, as on a normal path.
	r, err = Load(fstest.MapFS{RedirectsFile + "/x": {Data: []byte("bad")}})
	if r != nil || err != nil {
		t.Fatalf("directory: %v, %v", r, err)
	}
	// Both files are checked, and errors from both reported.
	_, err = Load(fstest.MapFS{RedirectsFile: {Data: []byte("bad\n")}, HeadersFile: {Data: []byte("  X: y\n")}})
	if err == nil || !strings.Contains(err.Error(), "_redirects line 1") || !strings.Contains(err.Error(), "_headers line 1") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedirect(t *testing.T) {
	r := mustRules(t, `
/old            /new
/dup            /first
/dup            /second
/moved/         /new/       301
/blog/:year/:slug  /posts/:year/:slug  308
/docs/*         /v2/:splat  307
/go/*           https://example.com/:splat 301
/q              /dest?fixed=1
/frag           /dest#section
/app/*          /app/index.html  200
/spa/*          /index.html?from=:splat  200
/open/*         /:splat
/lit/*          /x/:other/:splatx
/:lang/about    /about?lang=:lang
/old            /never
`, "")
	cases := []struct {
		path, query string
		status      int
		loc         string
	}{
		{"/old", "", 302, "/new"},
		{"/old", "a=1&b=2", 302, "/new?a=1&b=2"},
		{"/old/", "", 0, ""}, // exact match, trailing slash matters
		{"/dup", "", 302, "/first"},
		{"/moved/", "", 301, "/new/"},
		{"/moved", "", 0, ""},
		{"/blog/2024/hello", "", 308, "/posts/2024/hello"},
		{"/blog/2024/hello/extra", "", 0, ""},
		{"/blog/2024/", "", 0, ""}, // :slug must match something
		{"/docs/a/b/c.html", "", 307, "/v2/a/b/c.html"},
		{"/docs/", "", 307, "/v2/"},
		{"/go/x y", "", 301, "https://example.com/x%20y"},
		{"/go/a?b#c", "", 301, "https://example.com/a%3Fb%23c"},
		{"/q", "a=1", 302, "/dest?fixed=1"},
		{"/frag", "a=1", 302, "/dest?a=1#section"},
		{"/app/settings/profile", "", 200, "/app/index.html"},
		{"/spa/x", "", 200, "/index.html"},
		{"/open//evil.example", "", 302, "/evil.example"}, // never protocol-relative
		{`/open/\evil.example`, "", 302, "/%5Cevil.example"},
		{"/open/a\r\nSet-Cookie: x", "", 302, "/a%0D%0ASet-Cookie:%20x"},
		{"/lit/abc", "", 302, "/x/:other/:splatx"},
		{"/fr/about", "", 302, "/about?lang=fr"},
		{"/missing", "", 0, ""},
	}
	for _, c := range cases {
		got, ok := r.Redirect(c.path, c.query)
		if !ok {
			if c.status != 0 {
				t.Errorf("%s: no match, want %d %s", c.path, c.status, c.loc)
			}
			continue
		}
		if got.Status != c.status || got.Location != c.loc {
			t.Errorf("%s?%s: got %d %q, want %d %q", c.path, c.query, got.Status, got.Location, c.status, c.loc)
		}
	}

	// First match wins across static and dynamic rules, in file order.
	r = mustRules(t, "/a/* /dynamic\n/a/b /static\n/c /static\n/:x /dynamic\n", "")
	for p, want := range map[string]string{"/a/b": "/dynamic", "/c": "/static", "/d": "/dynamic"} {
		if got, _ := r.Redirect(p, ""); got.Location != want {
			t.Errorf("%s: got %q, want %q", p, got.Location, want)
		}
	}

	// Rewrites decode the path to serve, and placeholders can't climb out:
	// the server cleans the path, which is rooted.
	r = mustRules(t, "/r/* /sub/:splat 200\n", "")
	if got, _ := r.Redirect("/r/a b/c", ""); got.Location != "/sub/a b/c" {
		t.Errorf("rewrite: %q", got.Location)
	}
}

func TestNilRules(t *testing.T) {
	var r *Rules
	if _, ok := r.Redirect("/", ""); ok {
		t.Error("nil rules matched a redirect")
	}
	h := http.Header{"Cache-Control": {"no-cache"}}
	r.ApplyHeaders(h, "/")
	if h.Get("Cache-Control") != "no-cache" {
		t.Error("nil rules changed headers")
	}
	if err := r.Compile(); err != nil {
		t.Error(err)
	}
}

func TestParseHeadersValid(t *testing.T) {
	hs, err := ParseHeaders([]byte(`# comment
/*
  X-Frame-Options: DENY
	content-security-policy: default-src 'self'; img-src data: https:
  ! X-Powered-By

/empty
/blog/:slug
  Link: </blog/:slug>; rel="canonical"
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 3 || hs[0].Path != "/*" || hs[1].Path != "/empty" || len(hs[1].Ops) != 0 {
		t.Fatalf("rules = %+v", hs)
	}
	want := []HeaderOp{
		{Name: "X-Frame-Options", Value: "DENY"},
		{Name: "Content-Security-Policy", Value: "default-src 'self'; img-src data: https:"},
		{Name: "X-Powered-By", Unset: true},
	}
	for i, op := range want {
		if hs[0].Ops[i] != op {
			t.Errorf("op %d = %+v, want %+v", i, hs[0].Ops[i], op)
		}
	}
}

func TestParseHeadersInvalid(t *testing.T) {
	for src, want := range map[string]string{
		"  X-A: b\n":                         "line 1: header line without a path",
		"/a\n  X-A b\n":                      `line 2: want "Name: value"`,
		"/a\n  : b\n":                        "line 2: missing header name",
		"/a\n  X A: b\n":                     `line 2: invalid header name "X A"`,
		"/a\n  X-A:\n":                       "line 2: header X-A has no value",
		"/a\n  !\n":                          "line 2: missing header name",
		"/a\n  ! Bad Name\n":                 "invalid header name",
		"/a\n  Content-Length: 1\n":          "Content-Length is set by the server",
		"/a\n  transfer-encoding: chunked\n": "Transfer-Encoding is set by the server",
		"/a\n  ! Content-Encoding\n":         "Content-Encoding is set by the server",
		"a\n":                                "line 1: path \"a\": must be a path starting with /",
		"https://x.example/*\n":              "only paths are supported",
		"/a b\n":                             "contains spaces",
		"/a?x\n":                             "query strings",
		"/*/*\n":                             "only one *",
		"/a\n  X-A: " + strings.Repeat("b", MaxHeaderLine) + "\n": "line 2: line is longer than 2000 bytes",
		"/a\n  X-A: b\x00c\n": "control character",
	} {
		_, err := ParseHeaders([]byte(src))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
		if err != nil && !strings.HasPrefix(err.Error(), "_headers line ") {
			t.Errorf("%q: err = %q, want it to name the file and line", src, err)
		}
	}
	// Header lines under an invalid path aren't reported again.
	_, err := ParseHeaders([]byte("bad\n  X-A: b\n  X-B: c\n"))
	var errs *Errors
	if !errors.As(err, &errs) || len(errs.List) != 1 {
		t.Errorf("err = %v, want one error", err)
	}
}

func TestParseHeadersLimit(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxHeaderRules; i++ {
		fmt.Fprintf(&b, "/p%d\n  X-A: b\n", i)
	}
	if _, err := ParseHeaders([]byte(b.String())); err != nil {
		t.Fatalf("%d rules: %v", MaxHeaderRules, err)
	}
	b.WriteString("/more\n")
	if _, err := ParseHeaders([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "more than 100 header rules") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyHeaders(t *testing.T) {
	r := mustRules(t, "", `
/*
  X-Robots-Tag: noindex
  Cache-Control: public, max-age=60
/assets/*
  X-Robots-Tag: nofollow
  ! Cache-Control
  Cache-Control: public, max-age=3600
/private/*
  ! X-Robots-Tag
  ! ETag
/blog/:slug
  Link: </blog/:slug>; rel="canonical"
  X-Splat: :splat stays
/files/*
  X-Path: :splat
`)
	cases := []struct {
		path string
		want map[string]string // "" = absent
	}{
		{"/index.html", map[string]string{"X-Robots-Tag": "noindex", "Cache-Control": "public, max-age=60", "ETag": `"abc"`}},
		{"/assets/app.js", map[string]string{"X-Robots-Tag": "noindex, nofollow", "Cache-Control": "public, max-age=3600"}},
		{"/private/x", map[string]string{"X-Robots-Tag": "", "ETag": "", "Cache-Control": "public, max-age=60"}},
		{"/blog/hello", map[string]string{"Link": `</blog/hello>; rel="canonical"`, "X-Splat": ":splat stays"}},
		{"/blog/hello/", map[string]string{"Link": ""}},
		{"/files/a\r\nb", map[string]string{"X-Path": "a%0D%0Ab"}},
	}
	for _, c := range cases {
		h := http.Header{}
		h.Set("Cache-Control", "no-cache") // server defaults
		h.Set("ETag", `"abc"`)
		r.ApplyHeaders(h, c.path)
		for k, want := range c.want {
			if got := h.Get(k); got != want {
				t.Errorf("%s: %s = %q, want %q", c.path, k, got, want)
			}
			if len(h.Values(k)) > 1 {
				t.Errorf("%s: %s has %d values, want them joined", c.path, k, len(h.Values(k)))
			}
		}
	}
}
