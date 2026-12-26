package server

import (
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/rosskukulinski/tspages/internal/audit"
	"github.com/rosskukulinski/tspages/internal/store"
)

const (
	defaultAuditLimit = 100
	maxAuditLimit     = 1000
)

// hdrTruncated is set to "true" on an /api/audit response that has fewer
// than limit entries because the search stopped before the start of the log.
const hdrTruncated = "X-Tspages-Truncated"

// auditLog is the audit log kept beside the sites in the data directory.
func auditLog(st *store.Store) *audit.Log {
	return audit.New(filepath.Join(st.Root, "audit.jsonl"))
}

// record appends a successful action to the audit log. The action has
// already happened, so a failed write is logged rather than returned.
func (s *Server) record(action, site, deployment, by string, meta *store.Meta) {
	err := s.audit.Append(audit.Entry{
		Action:     action,
		Site:       site,
		Deployment: deployment,
		By:         by,
		Meta:       meta,
	})
	if err != nil {
		log.Printf("audit: %s site=%s: %v", action, site, err)
	}
}

// findDeployment returns the site's retained deployment id, or its live one
// when id is empty, so a rollback or delete can record the deployment's
// Meta. The zero Deployment means none was found.
func (s *Server) findDeployment(site, id string) store.Deployment {
	deps, _ := s.cfg.Store.Deployments(site)
	for _, d := range deps {
		if (id == "" && d.Current) || (id != "" && d.ID == id) {
			return d
		}
	}
	return store.Deployment{}
}

func parseAuditLimit(raw string) (int, error) {
	if raw == "" {
		return defaultAuditLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid limit %q: want a positive integer", raw)
	}
	return min(n, maxAuditLimit), nil
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	site := r.URL.Query().Get("site")
	if site != "" && !store.ValidName(site) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid site name %q", site))
		return
	}
	limit, err := parseAuditLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Filter each entry by its own site name: the log keeps entries of
	// deleted sites, which aren't in the store's list.
	visible := s.controlVisible(r)
	if site != "" && !visible(site) {
		writeError(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	entries, truncated, err := s.audit.ReadFunc(func(e audit.Entry) bool {
		return (site == "" || e.Site == site) && visible(e.Site)
	}, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if truncated {
		w.Header().Set(hdrTruncated, "true")
	}
	writeJSON(w, http.StatusOK, entries)
}

type sitePage struct {
	Name        string
	URL         string
	Public      bool // stored setting
	PublicLive  bool // Funnel listener is up
	Deployments []store.Deployment
	Audit       []audit.Entry
	Truncated   bool // the log goes back further than was searched for Audit
}

var siteTmpl = template.Must(template.New("site").Parse(`{{define "source"}}{{if .CommitURL}}<a href="{{.CommitURL}}"><code>{{.ShortCommit}}</code></a>{{end}}
{{if .Ref}}<code>{{.Ref}}</code>{{end}}{{if .RunURL}} · <a href="{{.RunURL}}">run</a>{{end}}{{end}}<!doctype html>
<html><head><meta charset="utf-8"><title>{{.Name}} · tspages</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:48rem;margin:3rem auto;padding:0 1rem}
table{width:100%;border-collapse:collapse}td,th{text-align:left;padding:.4rem;border-bottom:1px solid #ddd}
code{font-size:.9em}</style></head><body>
<p><a href="/">tspages</a></p>
<h1>{{if .URL}}<a href="{{.URL}}">{{.Name}}</a>{{else}}{{.Name}}{{end}}</h1>
{{if or .Deployments .Public}}<p>Access: {{if .PublicLive}}<strong>public</strong> on the internet (Funnel){{else if .Public}}<strong>public</strong> (Funnel down){{else}}tailnet only{{end}}</p>{{end}}
<h2>Deployments</h2>
{{if .Deployments}}<table><tr><th>Deployment</th><th>Source</th><th>Created</th></tr>
{{range .Deployments}}<tr><td><code>{{.ID}}</code>{{if .Current}} <strong>live</strong>{{end}}</td>
<td>{{with .Meta}}{{template "source" .}}{{if .DeployedBy}}<br><small>by {{.DeployedBy}}</small>{{end}}{{end}}</td>
<td>{{.CreatedAt.Format "2006-01-02 15:04 MST"}}</td></tr>{{end}}
</table>{{else}}<p>No retained deployments.</p>{{end}}
<h2>History</h2>
{{if .Audit}}<table><tr><th>When</th><th>Action</th><th>Deployment</th><th>By</th></tr>
{{range .Audit}}<tr><td>{{.Time.Format "2006-01-02 15:04 MST"}}</td><td>{{.Action}}</td>
<td>{{if .Deployment}}<code>{{.Deployment}}</code>{{end}}{{with .Meta}}<br>{{template "source" .}}{{end}}</td>
<td>{{.By}}</td></tr>{{end}}
</table>{{else}}<p>No recorded changes.</p>{{end}}
{{if .Truncated}}<p>Only the newest part of the audit log is searched; older changes may be missing here.</p>{{end}}
</body></html>`))

// handleSitePage shows a site's retained deployments and its audit
// entries. A deleted site still has a page while its history is in the part
// of the log that is searched.
func (s *Server) handleSitePage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !store.ValidName(name) || !s.controlVisible(r)(name) {
		http.NotFound(w, r)
		return
	}
	deps, err := s.cfg.Store.Deployments(name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	entries, truncated, err := s.audit.Read(name, defaultAuditLimit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(deps) == 0 && len(entries) == 0 {
		http.NotFound(w, r)
		return
	}
	page := sitePage{Name: name, Deployments: deps, Audit: entries, Truncated: truncated}
	if cfg, err := s.cfg.Store.Settings(name); err == nil {
		page.Public = cfg.Public
	}
	s.mu.Lock()
	if n, ok := s.sites[name]; ok {
		page.URL = "https://" + n.fqdn
		page.PublicLive = n.isPublic()
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = siteTmpl.Execute(w, page)
}
