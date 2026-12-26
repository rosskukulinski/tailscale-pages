package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rosskukulinski/tspages/internal/store"
	"github.com/rosskukulinski/tspages/internal/tsapi"
)

// deleteEnv is a funnelEnv whose device deletions are recorded in deleted
// and answered with apiErr.
type deleteEnv struct {
	*funnelEnv
	deleted []string
	apiErr  error
	log     bytes.Buffer
}

func newDeleteEnv(t *testing.T, sites ...string) *deleteEnv {
	t.Helper()
	st := &store.Store{Root: t.TempDir()}
	deploySites(t, st, sites...)
	e := &deleteEnv{funnelEnv: newFunnelEnv(t, st)}
	e.srv.cfg.DeleteDevice = func(_ context.Context, id string) error {
		e.deleted = append(e.deleted, id)
		return e.apiErr
	}
	log.SetOutput(&e.log)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return e
}

// stateDir creates host's node state, with id recorded unless it's empty.
func (e *deleteEnv) stateDir(host, id string) string {
	e.t.Helper()
	dir := filepath.Join(e.srv.cfg.StateDir, host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	recordDevice(dir, id)
	return dir
}

func (e *deleteEnv) delete(site string) int {
	e.t.Helper()
	return e.do(http.MethodDelete, "/api/sites/"+site, "alice@example.com", &capRule{Deploy: []string{"*"}}).Code
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// Deleting a site deletes exactly its own device, and an API failure is
// logged with the device left behind but doesn't stop the delete.
func TestDeleteRemovesDevice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		apiErr  error
		wantLog string
	}{
		{"ok", nil, `removed device nDOCS ("docs")`},
		{"API failure", errors.New("boom"), `device nDOCS ("docs") is left behind on the tailnet, remove it with ` + "`tspages prune-devices`" + ` or in the admin console: boom`},
		{"not found", tsapi.ErrNotFound, `has no device nDOCS ("docs")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDeleteEnv(t, "docs", "blog")
			e.apiErr = tc.apiErr
			e.addNode("docs").deviceID = "nDOCS"
			e.addNode("blog").deviceID = "nBLOG"
			docs, blog := e.stateDir("docs", "nDOCS"), e.stateDir("blog", "nBLOG")

			if code := e.delete("docs"); code != http.StatusNoContent {
				t.Fatalf("delete = %d", code)
			}
			if !slices.Equal(e.deleted, []string{"nDOCS"}) {
				t.Errorf("deleted devices %v, want nDOCS", e.deleted)
			}
			if !strings.Contains(e.log.String(), tc.wantLog) {
				t.Errorf("log = %q, want %q", e.log.String(), tc.wantLog)
			}
			if !gone(docs) || gone(blog) {
				t.Errorf("state gone: docs=%v blog=%v", gone(docs), gone(blog))
			}
			if _, err := e.st.Current("docs"); !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("site still in the store: %v", err)
			}
		})
	}
}

// A site whose node isn't running (it failed to start) still has a device.
func TestDeleteRemovesDeviceOfStoppedNode(t *testing.T) {
	e := newDeleteEnv(t, "docs", "old", "fresh")
	docs, old := e.stateDir("docs", "nDOCS"), e.stateDir("old", "")
	for _, site := range []string{"docs", "old", "fresh"} {
		if code := e.delete(site); code != http.StatusNoContent {
			t.Fatalf("delete %s = %d", site, code)
		}
	}
	if !slices.Equal(e.deleted, []string{"nDOCS"}) {
		t.Errorf("deleted devices %v, want nDOCS", e.deleted)
	}
	if !gone(docs) || !gone(old) {
		t.Error("state left behind")
	}
	if l := e.log.String(); !strings.Contains(l, "site old: its device ID isn't known") || strings.Contains(l, "site fresh: its") {
		t.Errorf("log = %q", l)
	}
}

// removeSite sees the name before the store has checked that the site
// exists, so it must never reach state that isn't a site's.
func TestDeleteLeavesOtherState(t *testing.T) {
	e := newDeleteEnv(t)
	control := e.stateDir("pages", "nCONTROL")
	recordDevice(e.srv.cfg.StateDir, "nROOT")
	for _, name := range []string{"pages", "..", ".", "", "../tsnet"} {
		e.srv.removeSite(name)
	}
	if code := e.delete("pages"); code != http.StatusNotFound {
		t.Errorf("delete pages = %d, want 404", code)
	}
	if len(e.deleted) != 0 || gone(control) {
		t.Fatalf("deleted devices %v; control state gone: %v", e.deleted, gone(control))
	}
}

// Both a start that is cancelled and one that completes anyway leave the
// device to removeSite.
func TestRemoveSiteDuringStartupDeletesDevice(t *testing.T) {
	for _, comesUp := range []bool{false, true} {
		f := newFakeStarter("p-doomed")
		f.ignoreCancel = comesUp
		f.devices = map[string]string{"p-doomed": "nDOOMED"}
		s := newTestServer(t, f, "doomed")
		var deleted []string
		s.cfg.DeleteDevice = func(_ context.Context, id string) error {
			deleted = append(deleted, id)
			return nil
		}
		dir := filepath.Join(s.cfg.StateDir, "p-doomed")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if !comesUp {
			recordDevice(dir, "nDOOMED") // from an earlier run
		}

		ch := ensureAsync(s, "doomed")
		f.waitEntered(t, "p-doomed")
		removed := make(chan struct{})
		go func() { s.removeSite("doomed"); close(removed) }()
		if comesUp {
			waitFor(t, "removeSite to mark the start", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				p := s.starting["doomed"]
				return p != nil && p.removed
			})
			f.release("p-doomed")
		}
		await(t, ch)
		<-removed
		if !slices.Equal(deleted, []string{"nDOOMED"}) {
			t.Errorf("comesUp=%v: deleted devices %v, want nDOOMED", comesUp, deleted)
		}
	}
}

func TestRecordDevice(t *testing.T) {
	dir := t.TempDir()
	if got := recordedDevice(dir); got != "" {
		t.Errorf("nothing recorded: %q", got)
	}
	recordDevice(dir, "n1")
	recordDevice(dir, "") // unknown: keeps what's there
	if got := recordedDevice(dir); got != "n1" {
		t.Errorf("recorded %q, want n1", got)
	}
}

// Without an OAuth client the server starts, and a deleted site's device
// is recorded for prune-devices instead.
func TestRunWithoutDeleteDevice(t *testing.T) {
	f := newFakeStarter()
	s := newTestServer(t, f)
	s.cfg.DeleteDevice = nil
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	waitFor(t, "the control plane to start", func() bool { return f.callCount("pages") == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func (e *deleteEnv) leftBehind(login string, rule *capRule) []leftDevice {
	e.t.Helper()
	rec := e.do(http.MethodGet, "/api/left-behind-devices", login, rule)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET left-behind-devices = %d %s", rec.Code, rec.Body)
	}
	var ds []leftDevice
	if err := json.Unmarshal(rec.Body.Bytes(), &ds); err != nil || ds == nil {
		e.t.Fatalf("body %q: %v", rec.Body, err)
	}
	return ds
}

func ids(ds []leftDevice) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

// A device the server couldn't remove is recorded; one it removed, or that
// the API says is already gone, is not.
func TestDeleteRecordsLeftBehind(t *testing.T) {
	all := &capRule{Deploy: []string{"*"}}
	for _, tc := range []struct {
		name     string
		noClient bool
		apiErr   error
		want     []string
		reason   string
	}{
		{"no OAuth client", true, nil, []string{"nDOCS"}, "the server has no OAuth client"},
		{"API failure", false, errors.New("boom"), []string{"nDOCS"}, "boom"},
		{"removed", false, nil, nil, ""},
		{"already gone", false, tsapi.ErrNotFound, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDeleteEnv(t, "docs")
			e.apiErr = tc.apiErr
			if tc.noClient {
				e.srv.cfg.DeleteDevice = nil
			}
			e.addNode("docs").deviceID = "nDOCS"
			e.stateDir("docs", "nDOCS")
			if code := e.delete("docs"); code != http.StatusNoContent {
				t.Fatalf("delete = %d", code)
			}
			ds := e.leftBehind("alice@example.com", all)
			if !slices.Equal(ids(ds), tc.want) {
				t.Fatalf("left behind %v, want %v", ids(ds), tc.want)
			}
			if len(ds) == 1 && (ds[0].Site != "docs" || ds[0].Hostname != "docs" || ds[0].Reason != tc.reason || ds[0].DeletedAt.IsZero()) {
				t.Errorf("entry = %+v", ds[0])
			}
			if tc.noClient && !strings.Contains(e.log.String(), "tspages prune-devices") {
				t.Errorf("log doesn't point at prune-devices: %q", e.log.String())
			}
		})
	}
}

// Callers see and forget only the devices of sites they may deploy.
func TestLeftBehindAuth(t *testing.T) {
	e := newDeleteEnv(t, "docs", "blog")
	e.srv.cfg.DeleteDevice = nil
	e.stateDir("docs", "nDOCS")
	e.stateDir("blog", "nBLOG")
	for _, site := range []string{"docs", "blog"} {
		if code := e.delete(site); code != http.StatusNoContent {
			t.Fatalf("delete %s = %d", site, code)
		}
	}
	docsOnly := &capRule{Deploy: []string{"docs"}}
	if got := ids(e.leftBehind("bob@example.com", docsOnly)); !slices.Equal(got, []string{"nDOCS"}) {
		t.Errorf("bob sees %v, want nDOCS", got)
	}
	if got := ids(e.leftBehind("eve@example.com", nil)); len(got) != 0 {
		t.Errorf("caller without a grant sees %v", got)
	}
	if got := ids(e.leftBehind("boot@example.com", nil)); len(got) != 2 {
		t.Errorf("-allow-users caller sees %v, want both", got)
	}

	forget := func(id, login string, rule *capRule) int {
		return e.do(http.MethodDelete, "/api/left-behind-devices/"+id, login, rule).Code
	}
	if code := forget("nBLOG", "bob@example.com", docsOnly); code != http.StatusForbidden {
		t.Errorf("bob forgetting blog's device = %d, want 403", code)
	}
	if code := forget("nNOPE", "bob@example.com", docsOnly); code != http.StatusNotFound {
		t.Errorf("forgetting an unknown device = %d, want 404", code)
	}
	if code := forget("nDOCS", "bob@example.com", docsOnly); code != http.StatusNoContent {
		t.Errorf("bob forgetting docs's device = %d, want 204", code)
	}
	if got := ids(e.leftBehind("alice@example.com", &capRule{Deploy: []string{"*"}})); !slices.Equal(got, []string{"nBLOG"}) {
		t.Errorf("left behind %v, want nBLOG", got)
	}
	if len(e.deleted) != 0 {
		t.Errorf("the server called the API: %v", e.deleted)
	}
}
