package server

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/rosskukulinski/tspages/internal/store"
)

// serve runs h on a loopback listener with newHTTPServer(h, t).
func serve(t *testing.T, h http.Handler, timeouts serverTimeouts) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(h)
	ts.Config = newHTTPServer(h, timeouts)
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// readUntilClosed reads from c until the server closes it, failing the
// test if that takes longer than limit.
func readUntilClosed(t *testing.T, c net.Conn, r *bufio.Reader, limit time.Duration) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(limit))
	_, err := io.Copy(io.Discard, r)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("server kept the connection open for %v", limit)
	}
}

func TestIdleConnectionClosed(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	ts := serve(t, ok, serverTimeouts{Idle: 100 * time.Millisecond})

	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Close {
		t.Fatal("server closed the connection after the response; want keep-alive")
	}
	readUntilClosed(t, c, r, 3*time.Second)
}

// newTimeoutServer is a control plane whose callers are all authorized
// (via -allow-users), with short read deadlines.
func newTimeoutServer(t *testing.T, body, deploy time.Duration) (*Server, *httptest.Server) {
	t.Helper()
	s := newTestServer(t, newFakeStarter())
	s.cfg.MaxUpload = 1 << 20
	s.cfg.Capability = testCap
	s.cfg.AllowUsers = []string{"dev@example.com"}
	s.whoIs = func(context.Context, string) (*apitype.WhoIsResponse, error) {
		return &apitype.WhoIsResponse{
			Node:        &tailcfg.Node{ComputedName: "laptop"},
			UserProfile: &tailcfg.UserProfile{LoginName: "dev@example.com"},
		}, nil
	}
	s.bodyTimeout, s.deployTimeout = body, deploy
	return s, serve(t, s.controlHandler(), controlTimeouts)
}

func TestControlStalledBodyCutOff(t *testing.T) {
	_, ts := newTimeoutServer(t, 100*time.Millisecond, 100*time.Millisecond)
	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Promise 100 bytes, send a few, then stall.
	fmt.Fprintf(c, "POST /api/sites/docs/rollback HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{\"dep")
	readUntilClosed(t, c, bufio.NewReader(c), 3*time.Second)
}

// slowReader returns p in chunks, sleeping between them.
type slowReader struct {
	p     []byte
	chunk int
	delay time.Duration
}

func (r *slowReader) Read(b []byte) (int, error) {
	if len(r.p) == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	n := copy(b[:min(len(b), r.chunk)], r.p)
	r.p = r.p[n:]
	return n, nil
}

func testTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := make([]byte, 64<<10) // incompressible, so the upload has some size
	rand.Read(body)
	for _, f := range []struct {
		name string
		data []byte
	}{{"index.html", []byte("hi")}, {"blob.bin", body}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(f.data)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestAuthorizedDeployOutlastsRequestDeadline(t *testing.T) {
	s, ts := newTimeoutServer(t, 100*time.Millisecond, 10*time.Second)
	tarball := testTarball(t)
	// About 600ms in all, six times the request deadline.
	body := &slowReader{p: tarball, chunk: len(tarball)/10 + 1, delay: 60 * time.Millisecond}
	resp, err := http.Post(ts.URL+"/api/sites/docs/deploy", "application/gzip", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deploy: code %d: %s", resp.StatusCode, b)
	}
	if deps, err := s.cfg.Store.Deployments("docs"); err != nil || len(deps) != 1 {
		t.Fatalf("Deployments = %v, %v; want one", deps, err)
	}
}

func TestControlSecurityHeaders(t *testing.T) {
	s := newTestServer(t, newFakeStarter(), "docs")
	h := s.controlHandler()
	want := map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "no-referrer",
		"Content-Security-Policy":   "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		"Strict-Transport-Security": "max-age=31536000",
	}
	for _, p := range []string{"/", "/sites/docs", "/api/sites", "/api/sites/nosuch/deployments"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code >= 500 {
			t.Fatalf("GET %s: code %d", p, rec.Code)
		}
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("GET %s: %s = %q, want %q", p, k, got, v)
			}
		}
	}
}

func TestServerTimeoutValues(t *testing.T) {
	for name, c := range map[string]struct {
		got  serverTimeouts
		want serverTimeouts
	}{
		"site":     {siteTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Read: 30 * time.Second, Idle: 2 * time.Minute}},
		"redirect": {redirectTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Read: 30 * time.Second, Write: 30 * time.Second, Idle: 2 * time.Minute}},
		"control":  {controlTimeouts, serverTimeouts{ReadHeader: 10 * time.Second, Idle: 2 * time.Minute}},
	} {
		if c.got != c.want {
			t.Errorf("%s timeouts = %+v, want %+v", name, c.got, c.want)
		}
	}
	if s := New(Config{Store: &store.Store{Root: t.TempDir()}}); s.bodyTimeout != 30*time.Second || s.deployTimeout != 15*time.Minute {
		t.Errorf("control read deadlines = %v, %v; want 30s, 15m", s.bodyTimeout, s.deployTimeout)
	}
}

func TestFunnelServerTimeouts(t *testing.T) {
	e := newFunnelEnv(t, &store.Store{Root: t.TempDir()})
	n := e.addNode("docs")
	if err := e.srv.setFunnel(n, true); err != nil {
		t.Fatal(err)
	}
	n.funnelMu.Lock()
	hs := n.funnelSrv
	n.funnelMu.Unlock()
	got := serverTimeouts{ReadHeader: hs.ReadHeaderTimeout, Read: hs.ReadTimeout, Write: hs.WriteTimeout, Idle: hs.IdleTimeout}
	if got != siteTimeouts {
		t.Fatalf("Funnel server timeouts = %+v, want %+v", got, siteTimeouts)
	}
}
