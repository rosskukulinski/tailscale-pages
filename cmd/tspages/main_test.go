package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rosskukulinski/tspages/internal/client"
)

// serve starts without an OAuth client, but refuses half of one or one the
// API rejects. An API that is down doesn't stop it.
func TestDeviceAPI(t *testing.T) {
	const idVar, secretVar = "TSPAGES_OAUTH_CLIENT_ID", "TSPAGES_OAUTH_CLIENT_SECRET"
	for _, tc := range []struct {
		name, id, secret string
		status           int
		wantErr          []string // empty: starts
		wantNil          bool     // starts without a client
	}{
		{"accepted", "id", "s3cret", 200, nil, false},
		{"API down", "id", "s3cret", 503, nil, false},
		{"rejected", "id", "s3cret", 401, []string{"rejected", "HTTP 401", "devices:core"}, false},
		{"nothing set", "", "", 200, nil, true},
		{"no ID", "", "s3cret", 200, []string{idVar + " is not", "devices:core"}, false},
		{"no secret", "id", "", 200, []string{secretVar + " is not"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"access_token":"tok"}`))
			}))
			defer ts.Close()
			t.Setenv(idVar, tc.id)
			t.Setenv(secretVar, tc.secret)
			api, err := deviceAPI(t.Context(), ts.URL)
			if len(tc.wantErr) == 0 {
				if err != nil || (api == nil) != tc.wantNil {
					t.Fatalf("deviceAPI = %v, %v", api, err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't mention %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error leaks the secret: %v", err)
			}
		})
	}
}

// pruneEnv is a stand-in control plane holding left-behind devices, and a
// stand-in Tailscale API answering deletes with status[id] (default 200).
type pruneEnv struct {
	left            []string // device IDs the control plane still lists
	deleted, forgot []string
	status          map[string]int
	server, apiBase string
}

func newPruneEnv(t *testing.T, ids ...string) *pruneEnv {
	t.Helper()
	e := &pruneEnv{left: ids, status: map[string]int{}}
	ctl := http.NewServeMux()
	ctl.HandleFunc("GET /api/left-behind-devices", func(w http.ResponseWriter, _ *http.Request) {
		var out []client.LeftBehindDevice
		for _, id := range e.left {
			out = append(out, client.LeftBehindDevice{ID: id, Site: "s-" + id, Hostname: "s-" + id, Reason: "no OAuth client"})
		}
		json.NewEncoder(w).Encode(out)
	})
	ctl.HandleFunc("DELETE /api/left-behind-devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		e.forgot = append(e.forgot, r.PathValue("id"))
		e.left = slices.DeleteFunc(e.left, func(id string) bool { return id == r.PathValue("id") })
		w.WriteHeader(http.StatusNoContent)
	})
	api := http.NewServeMux()
	api.HandleFunc("DELETE /api/v2/device/{id}", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tskey-api-k" {
			t.Errorf("Authorization = %q", got)
		}
		e.deleted = append(e.deleted, r.PathValue("id"))
		if code := e.status[r.PathValue("id")]; code != 0 {
			w.WriteHeader(code)
		}
	})
	cs, as := httptest.NewServer(ctl), httptest.NewServer(api)
	t.Cleanup(cs.Close)
	t.Cleanup(as.Close)
	e.server, e.apiBase = cs.URL, as.URL
	for _, v := range []string{"TAILSCALE_API_KEY", "TAILSCALE_OAUTH_CLIENT_ID", "TAILSCALE_OAUTH_CLIENT_SECRET"} {
		t.Setenv(v, "")
	}
	return e
}

func (e *pruneEnv) run(t *testing.T, args ...string) error {
	t.Helper()
	return pruneDevicesCmd(t.Context(), append([]string{"-server", e.server}, args...), e.apiBase)
}

// prune-devices removes exactly the devices the server lists, and only
// with -yes. A device the API doesn't know is kept unless -forget-missing.
func TestPruneDevices(t *testing.T) {
	t.Run("lists without -yes", func(t *testing.T) {
		e := newPruneEnv(t, "n1", "n2")
		if err := e.run(t); err != nil {
			t.Fatal(err)
		}
		if len(e.deleted)+len(e.forgot) != 0 {
			t.Errorf("deleted %v, forgot %v", e.deleted, e.forgot)
		}
	})
	t.Run("-yes needs a credential", func(t *testing.T) {
		e := newPruneEnv(t, "n1")
		if err := e.run(t, "-yes"); err == nil || !strings.Contains(err.Error(), "TAILSCALE_API_KEY") {
			t.Fatalf("err = %v", err)
		}
		if len(e.deleted) != 0 {
			t.Errorf("deleted %v", e.deleted)
		}
	})
	t.Run("-yes removes and forgets", func(t *testing.T) {
		e := newPruneEnv(t, "n1", "nFAIL", "nGONE")
		t.Setenv("TAILSCALE_API_KEY", "tskey-api-k")
		e.status["nFAIL"] = http.StatusInternalServerError
		e.status["nGONE"] = http.StatusNotFound
		if err := e.run(t, "-yes"); err == nil {
			t.Fatal("no error for the devices that weren't pruned")
		}
		if !slices.Equal(e.deleted, []string{"n1", "nFAIL", "nGONE"}) || !slices.Equal(e.forgot, []string{"n1"}) {
			t.Fatalf("deleted %v, forgot %v", e.deleted, e.forgot)
		}
		delete(e.status, "nFAIL")
		e.deleted = nil
		if err := e.run(t, "-yes", "-forget-missing"); err != nil {
			t.Fatal(err)
		}
		if len(e.left) != 0 {
			t.Errorf("still left behind: %v", e.left)
		}
	})
	t.Run("nothing left", func(t *testing.T) {
		e := newPruneEnv(t)
		t.Setenv("TAILSCALE_API_KEY", "tskey-api-k")
		if err := e.run(t, "-yes"); err != nil || len(e.deleted) != 0 {
			t.Fatalf("err = %v, deleted %v", err, e.deleted)
		}
	})
}
