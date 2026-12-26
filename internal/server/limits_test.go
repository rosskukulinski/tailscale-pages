package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rosskukulinski/tspages/internal/archive"
	"github.com/rosskukulinski/tspages/internal/client"
	"github.com/rosskukulinski/tspages/internal/store"
)

// A deploy past the site limit gets a 409 the CLI can show, even mid-upload,
// and existing sites still deploy.
func TestDeploySiteLimit(t *testing.T) {
	s, ts := newTimeoutServer(t, 10*time.Second, 10*time.Second)
	s.cfg.MaxUpload = 16 << 20
	s.cfg.Store.MaxSites = 1
	deploySites(t, s.cfg.Store, "docs")
	logs := captureLog(t)

	dir := t.TempDir()
	big := make([]byte, 4<<20) // larger than the server drains before closing
	rand.Read(big)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644)

	_, err := client.Deploy(t.Context(), ts.URL, "blog", dir, client.Source{})
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "-max-sites") {
		t.Fatalf("Deploy of a second site = %v, want 409 naming -max-sites", err)
	}
	if !strings.Contains(logs.String(), "denied action=deploy site=blog by=dev@example.com: ") {
		t.Errorf("refusal not logged: %s", logs)
	}
	if _, err := client.Deploy(t.Context(), ts.URL, "docs", dir, client.Source{}); err != nil {
		t.Fatalf("Deploy of the existing site: %v", err)
	}
}

// fillSlots admits deploys until no more fit, and returns a function that
// releases them.
func fillSlots(t *testing.T, st *store.Store) func() {
	t.Helper()
	var releases []func()
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		release, err := st.Admit(ctx, "docs")
		cancel()
		if err != nil {
			break
		}
		releases = append(releases, release)
	}
	if len(releases) != 4 {
		t.Fatalf("%d parallel deploys admitted, want 4", len(releases))
	}
	return func() {
		for _, r := range releases {
			r()
		}
	}
}

// readFlag records whether it was read.
type readFlag struct {
	io.Reader
	read atomic.Bool
}

func (r *readFlag) Read(p []byte) (int, error) {
	r.read.Store(true)
	return r.Reader.Read(p)
}

func TestDeployWaitsBeforeReadingUpload(t *testing.T) {
	s, _ := newTimeoutServer(t, 10*time.Second, 10*time.Second)
	release := fillSlots(t, s.cfg.Store)
	body := &readFlag{Reader: bytes.NewReader(testTarball(t))}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.controlHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sites/docs/deploy", body))
	}()
	select {
	case <-done:
		t.Fatalf("deploy didn't wait: %d %s", rec.Code, rec.Body)
	case <-time.After(50 * time.Millisecond):
	}
	if body.read.Load() {
		t.Fatal("upload was read while the deploy waited")
	}
	release()
	<-done
	if rec.Code != http.StatusOK || !body.read.Load() {
		t.Fatalf("deploy after waiting: %d %s", rec.Code, rec.Body)
	}
}

// Waiting longer than the request read deadline doesn't fail the upload.
func TestDeployWaitOutlastsRequestDeadline(t *testing.T) {
	// Larger than the server buffers for an unread HTTP/2 stream (1 MiB), so
	// part of the upload is still to come when the deploy gets its turn.
	dir := t.TempDir()
	big := make([]byte, 4<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644)
	var upload bytes.Buffer
	if err := archive.Write(&upload, dir); err != nil {
		t.Fatal(err)
	}
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			s, _ := newTimeoutServer(t, 100*time.Millisecond, 10*time.Second)
			s.cfg.MaxUpload = 16 << 20
			ts := httptest.NewUnstartedServer(s.controlHandler())
			ts.EnableHTTP2 = h2
			ts.StartTLS()
			defer ts.Close()

			release := fillSlots(t, s.cfg.Store)
			time.AfterFunc(400*time.Millisecond, release)
			resp, err := ts.Client().Post(ts.URL+"/api/sites/docs/deploy", "application/gzip", bytes.NewReader(upload.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || (resp.ProtoMajor == 2) != h2 {
				t.Fatalf("deploy: %s %d: %s", resp.Proto, resp.StatusCode, b)
			}
		})
	}
}

func TestTruncatedAuditIsReported(t *testing.T) {
	s := newTestServer(t, newFakeStarter(), "docs")
	h := s.controlHandler()
	s.record("deploy", "docs", "d1", "ci", nil)
	for _, p := range []string{"/api/audit?site=docs", "/sites/docs"} {
		rec := ctrlGet(h, nobodyAddr, p)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "d1") || rec.Header().Get(hdrTruncated) != "" || strings.Contains(rec.Body.String(), "may be missing") {
			t.Fatalf("%s on a short log: %d %v\n%s", p, rec.Code, rec.Header(), rec.Body)
		}
	}

	// Push docs's entry out of the part of the log that is searched.
	line := `{"time":"2026-01-01T00:00:00Z","action":"deploy","site":"blog","deployment":"b","by":"ci"}` + "\n"
	f, err := os.OpenFile(filepath.Join(s.cfg.Store.Root, "audit.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat(line, 5<<20/len(line))); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rec := ctrlGet(h, nobodyAddr, "/api/audit?site=docs")
	if rec.Code != http.StatusOK || rec.Header().Get(hdrTruncated) != "true" || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("/api/audit: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if rec := ctrlGet(h, nobodyAddr, "/sites/docs"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "may be missing") {
		t.Errorf("site page: %d\n%s", rec.Code, rec.Body)
	}
	// A full page of recent entries is not cut short.
	if rec := ctrlGet(h, nobodyAddr, "/api/audit?limit=5"); rec.Header().Get(hdrTruncated) != "" {
		t.Error("/api/audit?limit=5 reported as truncated")
	}
}
