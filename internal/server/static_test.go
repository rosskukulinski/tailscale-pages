package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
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
		serveStatic(rec, httptest.NewRequest(http.MethodGet, c.path, nil), fsys)
		if rec.Code != c.code {
			t.Errorf("%s: code %d, want %d", c.path, rec.Code, c.code)
		}
		if c.body != "" && !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s: body %q, want %q", c.path, rec.Body.String(), c.body)
		}
	}
}
