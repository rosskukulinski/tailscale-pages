package server

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/rosskukulinski/tailscale-pages/internal/store"
)

// siteHandler serves the live deployment of one site with GitHub Pages-like
// semantics: /foo/ -> foo/index.html, /foo -> foo.html, and a custom
// 404.html when present.
func siteHandler(st *store.Store, name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		serveStatic(w, r, os.DirFS(root))
	})
}

func serveStatic(w http.ResponseWriter, r *http.Request, fsys fs.FS) {
	p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if p == "" {
		p = "."
	}

	if fi, err := fs.Stat(fsys, p); err == nil && fi.IsDir() {
		if !strings.HasSuffix(r.URL.Path, "/") {
			target := r.URL.Path + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		p = path.Join(p, "index.html")
	}

	for _, cand := range []string{p, p + ".html"} {
		if serveFile(w, r, fsys, cand) {
			return
		}
	}

	if f, err := fsys.Open("404.html"); err == nil {
		defer f.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, f)
		}
		return
	}
	http.NotFound(w, r)
}

// serveFile serves name if it is a regular file, reporting whether it did.
func serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) bool {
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
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), rs)
	return true
}
