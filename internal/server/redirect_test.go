package server

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRedirectHTTPS checks that the port-80 redirect always stays on the
// node's own host, whatever the request target (#36).
func TestRedirectHTTPS(t *testing.T) {
	const fqdn = "docs.example.ts.net"
	h := redirectHTTPS(fqdn)
	cases := []struct{ target, want string }{
		{"/", "https://" + fqdn + "/"},
		{"/blog/?x=1", "https://" + fqdn + "/blog/?x=1"},
		{"/a%2Fb", "https://" + fqdn + "/a%2Fb"},
		{"x:@evil.example/", ""},
		{"//evil.example/x", "https://" + fqdn + "//evil.example/x"},
		{"https://evil.example/x", "https://" + fqdn + "/x"},
		{"*", ""},
	}
	for _, c := range cases {
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + c.target + " HTTP/1.1\r\nHost: " + fqdn + "\r\n\r\n")))
		if err != nil {
			t.Fatalf("%s: %v", c.target, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://"+fqdn+"/") {
			t.Errorf("%s: %d Location %q, want it on https://%s/", c.target, rec.Code, loc, fqdn)
		}
		if c.want != "" && loc != c.want {
			t.Errorf("%s: Location %q, want %q", c.target, loc, c.want)
		}
	}
}
