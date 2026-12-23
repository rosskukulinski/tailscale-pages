package server

import (
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/rosskukulinski/tspages/internal/rules"
	"github.com/rosskukulinski/tspages/internal/store"
)

// siteHandler serves the live deployment of one site with GitHub Pages-like
// semantics: /foo/ -> foo/index.html, /foo -> foo.html, and a custom
// 404.html when present. A non-nil gate must allow each request first;
// otherwise the caller gets a bare 403. Requests from the Funnel listener
// skip the gate: a site on Funnel is public, and they have no tailnet
// identity to check.
func siteHandler(st *store.Store, name string, gate *viewGate) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate != nil && !fromFunnel(r) && !gate.allow(r) {
			forbidden(w)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		root, err := st.Current(name)
		if err != nil {
			http.Error(w, "site not deployed", http.StatusNotFound)
			return
		}
		serveStatic(w, r, os.DirFS(root), st.Manifest(root))
	})
}

// serveStatic serves fsys. m describes its files and may be nil, for
// deployments made before manifests existed.
//
// The deployment's _redirects rules run first, whether or not a file
// matches; a 200 rule serves another path instead. Its _headers rules
// apply to every response except redirects, matched on the request path.
//
// A path longer than rules.MaxPathLen gets 414 before any of that: it
// can't name a file, and matching rules against it would be costly.
func serveStatic(w http.ResponseWriter, r *http.Request, fsys fs.FS, m *store.Manifest) {
	if len(r.URL.Path) > rules.MaxPathLen {
		http.Error(w, "request path too long", http.StatusRequestURITooLong)
		return
	}
	rs := m.SiteRules()
	reqPath := requestPath(r.URL.Path)
	p, rewritten := reqPath, false
	if t, ok := rs.Redirect(reqPath, r.URL.RawQuery); ok {
		if t.Status != http.StatusOK {
			w.Header().Set("Location", t.Location)
			w.WriteHeader(t.Status)
			return
		}
		// The rewritten path is cleaned below, so it stays in the tree.
		p, rewritten = t.Location, true
	}
	custom := func(h http.Header) { rs.ApplyHeaders(h, reqPath) }

	name := strings.TrimPrefix(path.Clean("/"+p), "/")
	if name == "" {
		name = "."
	}
	if fi, err := fs.Stat(fsys, name); err == nil && fi.IsDir() {
		if !rewritten && !strings.HasSuffix(r.URL.Path, "/") {
			http.Redirect(w, r, dirRedirect(name, r.URL.RawQuery), http.StatusMovedPermanently)
			return
		}
		name = path.Join(name, "index.html")
	}

	for _, cand := range []string{name, name + ".html"} {
		if serveFile(w, r, fsys, m, cand, custom) {
			return
		}
	}

	if f, err := fsys.Open("404.html"); err == nil {
		defer f.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		custom(w.Header())
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, f)
		}
		return
	}
	custom(w.Header())
	http.NotFound(w, r)
}

// dirRedirect is the Location for a directory requested without its
// trailing slash: name (cleaned, relative to the site root, "." for the
// root) as an escaped absolute path ending in /, then rawQuery. It is
// built from the cleaned path, never the raw request path, so it can't
// start with // or /\ and name another host.
func dirRedirect(name, rawQuery string) string {
	p := "/"
	if name != "." {
		p = "/" + name + "/"
	}
	u := url.URL{Path: p, RawQuery: rawQuery}
	return u.String()
}

// requestPath is the cleaned request path, keeping a trailing slash, as
// _headers and _redirects patterns match it.
func requestPath(p string) string {
	c := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c
}

// serveFile serves name if it is a regular file, reporting whether it did.
// It serves the gzip copy when there is one and the client accepts gzip.
// custom applies the site's _headers after the defaults. The rules files
// themselves are never served.
func serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, m *store.Manifest, name string, custom func(http.Header)) bool {
	if name == rules.HeadersFile || name == rules.RedirectsFile {
		return false
	}
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return true
	}

	e, _ := m.File(name)
	gzipped := false
	// Range requests get the identity file: byte ranges of the gzip copy
	// aren't what the client asked for.
	if e.Gzip && r.Header.Get("Range") == "" && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		if gf, err := m.OpenGzip(name); err == nil {
			defer gf.Close()
			if grs, ok := gf.(io.ReadSeeker); ok {
				rs, gzipped = grs, true
			}
		}
	}
	setFileHeaders(w.Header(), name, e, gzipped)
	custom(w.Header())
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), rs)
	return true
}

// setFileHeaders sets the default response headers for file name (a path
// in the site tree) before it is served: Cache-Control, ETag, and the
// headers that go with the gzip copy. e is the zero FileEntry when the
// deployment has no manifest. The site's _headers rules are applied after
// this, overriding these defaults.
func setFileHeaders(h http.Header, name string, e store.FileEntry, gzipped bool) {
	h.Set("Cache-Control", cacheControl(name))
	if e.Gzip {
		h.Set("Vary", "Accept-Encoding")
	}
	if e.SHA256 == "" {
		return
	}
	if gzipped {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Type", store.CompressibleTypes[strings.ToLower(path.Ext(name))])
		h.Set("ETag", `"`+e.SHA256+`-gzip"`)
	} else {
		h.Set("ETag", `"`+e.SHA256+`"`)
	}
}

// hashedNameRE matches file names with a content hash before the extension,
// as Vite (index-BxT3k9_a.js) and webpack ([name]-[contenthash].js) emit:
// a dash, then 8 or more of [A-Za-z0-9_-], then one extension.
var hashedNameRE = regexp.MustCompile(`^.+-([A-Za-z0-9_-]{8,})\.[A-Za-z0-9]+$`)

// cacheControl returns the default Cache-Control for file name. HTML and
// files without a content hash in their name are revalidated on every use
// (cheap with an ETag); files with a hash are cached for a year.
//
// The hash must contain a digit, so names like my-long-filename.js or
// Roboto-BoldItalic.woff2 aren't mistaken for hashed files. Hashes without
// a digit (rare) just get no-cache, which is safe.
func cacheControl(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if ext == ".html" || ext == ".htm" {
		return "no-cache"
	}
	sm := hashedNameRE.FindStringSubmatch(path.Base(name))
	if sm == nil || !strings.ContainsAny(sm[1], "0123456789") {
		return "no-cache"
	}
	return "public, max-age=31536000, immutable"
}

// acceptsGzip reports whether an Accept-Encoding header value allows gzip.
func acceptsGzip(ae string) bool {
	star := false
	for _, part := range strings.Split(ae, ",") {
		coding, params, _ := strings.Cut(part, ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding != "gzip" && coding != "x-gzip" && coding != "*" {
			continue
		}
		ok := true
		for _, p := range strings.Split(params, ";") {
			k, v, _ := strings.Cut(p, "=")
			if strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				ok = err == nil && q > 0
			}
		}
		if coding == "*" {
			star = ok
			continue
		}
		return ok
	}
	return star
}
