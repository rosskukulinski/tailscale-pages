// Package client talks to a tspages control plane over the tailnet.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/rosskukulinski/tspages/internal/archive"
	"github.com/rosskukulinski/tspages/internal/store"
)

// DeployResult is the control plane's response to a deploy.
type DeployResult struct {
	Site       string `json:"site"`
	Deployment string `json:"deployment"`
	URL        string `json:"url"`
	Warning    string `json:"warning"`
}

// Source describes where a deployment came from. Empty fields are omitted.
type Source struct {
	URL    string // repository URL, e.g. https://github.com/owner/repo
	Commit string
	Ref    string
	RunURL string // CI run that produced the deployment
}

// SourceFromEnv returns the source of the current GitHub Actions run, or the
// zero Source outside Actions.
func SourceFromEnv() Source {
	if os.Getenv("GITHUB_ACTIONS") != "true" {
		return Source{}
	}
	server, repo, run := os.Getenv("GITHUB_SERVER_URL"), os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_RUN_ID")
	src := Source{Commit: os.Getenv("GITHUB_SHA"), Ref: os.Getenv("GITHUB_REF")}
	if server != "" && repo != "" {
		src.URL = server + "/" + repo
		if run != "" {
			src.RunURL = src.URL + "/actions/runs/" + run
		}
	}
	// On pull_request events GITHUB_SHA is a synthetic merge commit; prefer the head.
	if sha := os.Getenv("TSPAGES_COMMIT"); sha != "" {
		src.Commit = sha
	}
	return src
}

func (s Source) setHeaders(h http.Header) {
	for k, v := range map[string]string{
		"X-Tspages-Source-Url": s.URL,
		"X-Tspages-Commit":     s.Commit,
		"X-Tspages-Ref":        s.Ref,
		"X-Tspages-Run-Url":    s.RunURL,
	} {
		if v != "" {
			h.Set(k, v)
		}
	}
}

// Deploy uploads dir as a new deployment of site.
func Deploy(ctx context.Context, server, site, dir string, src Source) (*DeployResult, error) {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(archive.Write(pw, dir)) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(server, "api/sites", site, "deploy"), pr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/gzip")
	src.setHeaders(req.Header)
	var out DeployResult
	if err := do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete removes site.
func Delete(ctx context.Context, server, site string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint(server, "api/sites", site), nil)
	if err != nil {
		return err
	}
	return do(req, nil)
}

// PublishResult is the control plane's response to publish and unpublish.
type PublishResult struct {
	Site   string `json:"site"`
	Public bool   `json:"public"`
	URL    string `json:"url"`
}

// SetPublic publishes site on Tailscale Funnel (public = true) or takes it
// back to tailnet-only.
func SetPublic(ctx context.Context, server, site string, public bool) (*PublishResult, error) {
	action := "unpublish"
	if public {
		action = "publish"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(server, "api/sites", site, action), nil)
	if err != nil {
		return nil, err
	}
	var out PublishResult
	if err := do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Site is one entry from the site list.
type Site struct {
	Name       string `json:"name"`
	Deployment string `json:"deployment"`
	UpdatedAt  string `json:"updated_at"`
	URL        string `json:"url"`
	Public     bool   `json:"public"`
	PublicLive bool   `json:"public_live"`
}

// List returns all sites.
func List(ctx context.Context, server string) ([]Site, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint(server, "api/sites"), nil)
	if err != nil {
		return nil, err
	}
	var out []Site
	return out, do(req, &out)
}

// Deployments returns the site's retained deployments, newest first.
func Deployments(ctx context.Context, server, site string) ([]store.Deployment, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint(server, "api/sites", site, "deployments"), nil)
	if err != nil {
		return nil, err
	}
	var out []store.Deployment
	return out, do(req, &out)
}

// Rollback makes the retained deployment id of site live again. An empty id
// selects the deployment before the current one.
func Rollback(ctx context.Context, server, site, id string) (*DeployResult, error) {
	body, err := json.Marshal(map[string]string{"deployment": id})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(server, "api/sites", site, "rollback"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out DeployResult
	if err := do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LeftBehindDevice is a deleted site's device that the server couldn't
// remove from the tailnet.
type LeftBehindDevice struct {
	ID        string `json:"id"`
	Site      string `json:"site"`
	Hostname  string `json:"hostname"`
	DeletedAt string `json:"deleted_at"`
	Reason    string `json:"reason"`
}

// LeftBehind lists the left-behind devices of the sites the caller may
// deploy.
func LeftBehind(ctx context.Context, server string) ([]LeftBehindDevice, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint(server, "api/left-behind-devices"), nil)
	if err != nil {
		return nil, err
	}
	var out []LeftBehindDevice
	return out, do(req, &out)
}

// ForgetLeftBehind tells the server a left-behind device has been removed.
func ForgetLeftBehind(ctx context.Context, server, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint(server, "api/left-behind-devices", id), nil)
	if err != nil {
		return err
	}
	return do(req, nil)
}

func endpoint(server string, parts ...string) string {
	for i, p := range parts {
		if i > 0 {
			parts[i] = url.PathEscape(p)
		}
	}
	return strings.TrimRight(server, "/") + "/" + strings.Join(parts, "/")
}

func do(req *http.Request, out any) error {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s: %s", resp.Status, e.Error)
		}
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
