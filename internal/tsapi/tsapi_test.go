package tsapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeAPI answers the token and device endpoints with the given statuses.
func fakeAPI(t *testing.T, tokenStatus, deleteStatus int) (*Client, *[]string) {
	t.Helper()
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		for k, want := range map[string]string{
			"grant_type": "client_credentials", "client_id": "id", "client_secret": "s3cret", "scope": "devices:core",
		} {
			if got := r.PostFormValue(k); got != want {
				t.Errorf("token request %s = %q, want %q", k, got, want)
			}
		}
		if r.URL.RawQuery != "" {
			t.Errorf("token request has a query string: %q", r.URL.RawQuery)
		}
		w.WriteHeader(tokenStatus)
		if tokenStatus == http.StatusOK {
			w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
		} else {
			w.Write([]byte(`{"message":"API token invalid"}`))
		}
	})
	mux.HandleFunc("DELETE /api/v2/device/{id}", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
		deleted = append(deleted, r.PathValue("id"))
		w.WriteHeader(deleteStatus)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return New(ts.URL+"/", "id", "s3cret"), &deleted
}

func TestDeleteDevice(t *testing.T) {
	c, deleted := fakeAPI(t, 200, 200)
	if err := c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(*deleted) != 0 {
		t.Fatalf("Check deleted %v", *deleted)
	}
	if err := c.DeleteDevice(t.Context(), "n1CNTRL"); err != nil {
		t.Fatal(err)
	}
	if len(*deleted) != 1 || (*deleted)[0] != "n1CNTRL" {
		t.Fatalf("deleted %v, want n1CNTRL", *deleted)
	}
	if err := c.DeleteDevice(t.Context(), ""); err == nil || len(*deleted) != 1 {
		t.Fatalf("empty ID: err=%v, deleted %v", err, *deleted)
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		token, delete        int
		rejected, isNotFound bool
	}{
		{"bad credential", 401, 200, true, false},
		{"scope not held", 403, 200, true, false},
		{"rate limited", 429, 200, false, false},
		{"API down", 503, 200, false, false},
		{"redirect not followed", 307, 200, false, false},
		{"device gone", 200, 404, false, true},
		{"delete refused", 200, 403, true, false},
		{"delete fails", 200, 500, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, deleted := fakeAPI(t, tc.token, tc.delete)
			err := c.DeleteDevice(t.Context(), "n1CNTRL")
			if err == nil {
				t.Fatal("no error")
			}
			if Rejected(err) != tc.rejected || errors.Is(err, ErrNotFound) != tc.isNotFound {
				t.Errorf("%v: Rejected=%v NotFound=%v", err, Rejected(err), errors.Is(err, ErrNotFound))
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error leaks the secret: %v", err)
			}
			if tc.token != 200 && len(*deleted) != 0 {
				t.Errorf("deleted %v without a token", *deleted)
			}
		})
	}
}

func TestUnreachableIsNotRejected(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	ts.Close()
	err := New(ts.URL, "id", "s3cret").Check(t.Context())
	if err == nil || Rejected(err) || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("err = %v", err)
	}
}

// An API key is sent as the bearer token; no OAuth token is requested.
func TestDeleteDeviceWithAPIKey(t *testing.T) {
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/oauth/token", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("requested an OAuth token with an API key")
		w.WriteHeader(http.StatusBadRequest)
	})
	mux.HandleFunc("DELETE /api/v2/device/{id}", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tskey-api-k" {
			t.Errorf("Authorization = %q", got)
		}
		deleted = append(deleted, r.PathValue("id"))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	if err := NewWithAPIKey(ts.URL, "tskey-api-k").DeleteDevice(t.Context(), "n1CNTRL"); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != "n1CNTRL" {
		t.Fatalf("deleted %v, want n1CNTRL", deleted)
	}
}
