// Package server runs the tspages control plane and one tsnet node per site.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"

	"github.com/rosskukulinski/tspages/internal/audit"
	"github.com/rosskukulinski/tspages/internal/store"
)

// Config configures a Server.
type Config struct {
	Store       *store.Store
	StateDir    string   // tsnet state, one subdir per node
	ControlHost string   // tailnet hostname of the control plane, e.g. "pages"
	SitePrefix  string   // prepended to site names to form their hostnames
	AuthKey     string   // tagged, reusable auth key; empty = interactive login
	Capability  string   // grant capability that authorizes deploys
	AllowUsers  []string // login names always allowed to deploy (bootstrap)
	MaxUpload   int64    // max compressed upload size
	Verbose     bool     // include tsnet backend logs

	// RequireViewGrant makes site nodes serve only callers with a "view"
	// grant of Capability matching the site; others get 403.
	RequireViewGrant bool

	// BranchSync, if set, runs once the control plane is up and must return
	// when ctx is done. It calls deployed after deploying a site, which
	// records it in the audit log and starts the site's node as an API
	// deploy would.
	BranchSync func(ctx context.Context, deployed func(site, deployment string, meta *store.Meta))

	// ManagedBy, if set, describes where a branch-managed site comes from
	// (e.g. "repo o/r, branch gh-pages"), or returns "" for other sites.
	// API deploys and deletes of a managed site are refused with 409.
	ManagedBy func(site string) string

	// DeleteDevice removes the device with the given node ID from the
	// tailnet, when its site is deleted. Run requires it.
	DeleteDevice func(ctx context.Context, nodeID string) error
}

// Server is the tspages daemon.
type Server struct {
	cfg     Config
	ctx     context.Context
	control *node
	audit   *audit.Log

	// startNode brings up a tsnet node and serves the handler mkHandler
	// returns for it. A field so tests can substitute a fake; New sets it
	// to startTSNode.
	startNode func(ctx context.Context, hostname string, mkHandler func(*tsnet.Server) (http.Handler, error)) (*node, error)

	// mu guards the fields below. It is never held while a node starts.
	mu       sync.Mutex
	sites    map[string]*node
	starting map[string]*pending // sites whose node is coming up
	closed   bool                // Run is shutting down; start no more nodes

	// Seams for tests, which have no tsnet node. whoIs nil means use the
	// control plane's LocalClient.
	whoIs        whoIsFunc
	listenFunnel func(*node) (net.Listener, error)
	closeFunnel  func(*node, net.Listener) error

	// Read deadlines the control plane sets on each request (bodyTimeout)
	// and on an authorized deploy upload (deployTimeout). Fields so tests
	// can shorten them; New sets controlBodyTimeout and deployBodyTimeout.
	bodyTimeout   time.Duration
	deployTimeout time.Duration
}

// pending is a site node that is starting. Callers of ensureSite for the
// same site wait on done and share the result.
type pending struct {
	done   chan struct{}
	cancel context.CancelFunc
	n      *node
	err    error

	// Set under s.mu. removed: removeSite was called while the node was
	// starting; orphan is then the node, if it came up, for removeSite to
	// log out and close.
	removed bool
	orphan  *node
}

var (
	errSiteRemoved  = errors.New("site was deleted while its node was starting")
	errShuttingDown = errors.New("server is shutting down")
)

// maxConcurrentStarts bounds how many existing sites Run starts at once.
const maxConcurrentStarts = 8

type node struct {
	hostname string
	fqdn     string
	deviceID string // the node's ID in the Tailscale API
	ts       *tsnet.Server
	handler  http.Handler // also served on Funnel while the site is public
	servers  []*http.Server

	funnelMu  sync.Mutex
	funnelLn  net.Listener // non-nil while the site is public
	funnelSrv *http.Server
}

// New returns a Server for cfg.
func New(cfg Config) *Server {
	s := &Server{
		cfg:           cfg,
		sites:         map[string]*node{},
		starting:      map[string]*pending{},
		audit:         auditLog(cfg.Store),
		listenFunnel:  tsnetListenFunnel,
		closeFunnel:   tsnetCloseFunnel,
		bodyTimeout:   controlBodyTimeout,
		deployTimeout: deployBodyTimeout,
	}
	s.startNode = s.startTSNode
	return s
}

// Run brings up the control plane and every deployed site, then blocks until
// ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	if s.cfg.DeleteDevice == nil {
		return errors.New("server: Config.DeleteDevice is not set")
	}
	s.ctx = ctx
	ctrl, err := s.startNode(ctx, s.cfg.ControlHost, func(*tsnet.Server) (http.Handler, error) {
		return s.controlHandler(), nil
	})
	if err != nil {
		return err
	}
	s.control = ctrl
	log.Printf("control plane: https://%s", ctrl.fqdn)

	sites, err := s.cfg.Store.Sites()
	if err != nil {
		return fmt.Errorf("listing sites: %w", err)
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxConcurrentStarts)
	for _, site := range sites {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			n, err := s.ensureSite(site.Name)
			if err != nil {
				log.Printf("site %s: %v", site.Name, err)
				return
			}
			log.Printf("site %s: https://%s", site.Name, n.fqdn)
		}()
	}

	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		if s.cfg.BranchSync != nil {
			s.cfg.BranchSync(ctx, s.siteDeployed)
		}
	}()

	<-ctx.Done()
	// Stop new starts (so the branch-sync poller can't start any), wait
	// for the poller to return and for in-flight starts to finish (their
	// contexts derive from ctx, so they fail fast), then close every
	// running node.
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	<-syncDone
	wg.Wait()
	s.mu.Lock()
	inflight := make([]*pending, 0, len(s.starting))
	for _, p := range s.starting {
		inflight = append(inflight, p)
	}
	s.mu.Unlock()
	for _, p := range inflight {
		<-p.done
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.sites {
		n.close()
	}
	ctrl.close()
	return nil
}

// startTSNode brings up a tsnet node and serves the handler mkHandler
// returns for it.
func (s *Server) startTSNode(ctx context.Context, hostname string, mkHandler func(*tsnet.Server) (http.Handler, error)) (*node, error) {
	logf := func(string, ...any) {}
	if s.cfg.Verbose {
		logf = func(format string, args ...any) { log.Printf("["+hostname+"] "+format, args...) }
	}
	ts := &tsnet.Server{
		Hostname: hostname,
		Dir:      filepath.Join(s.cfg.StateDir, hostname),
		AuthKey:  s.cfg.AuthKey,
		Logf:     logf,
		UserLogf: func(format string, args ...any) { log.Printf("["+hostname+"] "+format, args...) },
	}
	st, err := ts.Up(ctx)
	if err != nil {
		// It may have registered a device all the same.
		recordDevice(ts.Dir, tsDeviceID(ts))
		ts.Close()
		return nil, fmt.Errorf("bringing up %s: %w", hostname, err)
	}
	var deviceID string
	if st.Self != nil {
		deviceID = string(st.Self.ID)
	}
	recordDevice(ts.Dir, deviceID)
	doms := ts.CertDomains()
	if len(doms) == 0 {
		ts.Close()
		return nil, fmt.Errorf("%s: no cert domains; enable MagicDNS and HTTPS certificates for the tailnet", hostname)
	}
	h, err := mkHandler(ts)
	if err != nil {
		ts.Close()
		return nil, err
	}
	n := &node{hostname: hostname, fqdn: doms[0], deviceID: deviceID, ts: ts, handler: h}

	tlsLn, err := ts.ListenTLS("tcp", ":443")
	if err != nil {
		ts.Close()
		return nil, err
	}
	plainLn, err := ts.Listen("tcp", ":80")
	if err != nil {
		ts.Close()
		return nil, err
	}
	timeouts := siteTimeouts
	if hostname == s.cfg.ControlHost {
		timeouts = controlTimeouts
	}
	main := newHTTPServer(h, timeouts)
	redirect := newHTTPServer(redirectHTTPS(n.fqdn), redirectTimeouts)
	go main.Serve(tlsLn)
	go redirect.Serve(plainLn)
	n.servers = []*http.Server{main, redirect}
	return n, nil
}

// Server timeouts. Every connection that sits idle between requests for
// idleTimeout is closed, so a client can't hold goroutines and buffers open
// for ever.
//
//   - Site servers (tailnet and Funnel) and port-80 redirectors never read
//     a request body, so ReadTimeout bounds headers and body at 30s.
//   - Redirectors also get a WriteTimeout; their responses are tiny. Site
//     servers get none: a large file to a slow client is legitimate.
//   - The control plane gets no server-wide ReadTimeout, since a deploy
//     upload can take minutes. controlMiddleware sets a per-request read
//     deadline of controlBodyTimeout instead, and handleDeploy extends it
//     to deployBodyTimeout once the caller is authorized and the deploy
//     has its turn (see storeDeploy). That is longer than the CLI's
//     10-minute limit, so a deploy the CLI still waits for is never cut
//     off by the server.
const (
	readHeaderTimeout    = 10 * time.Second
	idleTimeout          = 2 * time.Minute
	siteReadTimeout      = 30 * time.Second
	redirectWriteTimeout = 30 * time.Second
	controlBodyTimeout   = 30 * time.Second
	deployBodyTimeout    = 15 * time.Minute
)

// serverTimeouts are the http.Server timeouts newHTTPServer sets. Zero
// means none.
type serverTimeouts struct {
	ReadHeader, Read, Write, Idle time.Duration
}

var (
	siteTimeouts     = serverTimeouts{ReadHeader: readHeaderTimeout, Read: siteReadTimeout, Idle: idleTimeout}
	redirectTimeouts = serverTimeouts{ReadHeader: readHeaderTimeout, Read: siteReadTimeout, Write: redirectWriteTimeout, Idle: idleTimeout}
	controlTimeouts  = serverTimeouts{ReadHeader: readHeaderTimeout, Idle: idleTimeout}
)

// newHTTPServer builds every http.Server tspages runs: tailnet TLS, port
// 80 and Funnel.
func newHTTPServer(h http.Handler, t serverTimeouts) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: t.ReadHeader,
		ReadTimeout:       t.Read,
		WriteTimeout:      t.Write,
		IdleTimeout:       t.Idle,
	}
}

// setReadDeadline sets the deadline for reading r's body. Test recorders
// don't support it; real connections (HTTP/1 and HTTP/2) do.
func setReadDeadline(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
}

func (n *node) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n.funnelMu.Lock()
	if n.funnelSrv != nil {
		_ = n.funnelSrv.Shutdown(ctx)
	}
	n.funnelMu.Unlock()
	for _, hs := range n.servers {
		_ = hs.Shutdown(ctx)
	}
	if n.ts != nil {
		_ = n.ts.Close()
	}
}

func redirectHTTPS(fqdn string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Built field by field, not by concatenating RequestURI: an opaque
		// request target (x:@evil.example/) would otherwise put text
		// after the host and send the browser elsewhere.
		u := url.URL{Scheme: "https", Host: fqdn, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
		if !strings.HasPrefix(u.Path, "/") {
			u.Path, u.RawPath = "/"+u.Path, ""
		}
		http.Redirect(w, r, u.String(), http.StatusMovedPermanently)
	})
}

// ensureSite starts the tsnet node for a site if it isn't already running.
// Concurrent calls for the same site share one startup; s.mu is not held
// while the node comes up.
func (s *Server) ensureSite(name string) (*node, error) {
	s.shareControlACMEAccount(s.cfg.SitePrefix + name)
	s.mu.Lock()
	if n, ok := s.sites[name]; ok {
		s.mu.Unlock()
		return n, nil
	}
	if p, ok := s.starting[name]; ok {
		s.mu.Unlock()
		<-p.done
		return p.n, p.err
	}
	if s.closed {
		s.mu.Unlock()
		return nil, errShuttingDown
	}
	ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
	p := &pending{done: make(chan struct{}), cancel: cancel}
	s.starting[name] = p
	s.mu.Unlock()

	n, err := s.startNode(ctx, s.cfg.SitePrefix+name, func(ts *tsnet.Server) (http.Handler, error) {
		return s.siteNodeHandler(ts, name)
	})
	cancel()
	if err == nil {
		// Before the node is registered or waiters are released, so they
		// see a public site already on Funnel. If the site was removed
		// meanwhile, closing the node below (or in removeSite) closes
		// the Funnel listener too.
		s.restoreFunnel(name, n)
	}

	s.mu.Lock()
	delete(s.starting, name)
	switch {
	case p.removed:
		p.orphan = n // nil if startup failed; removeSite cleans up
		n, err = nil, errSiteRemoved
	case err == nil && s.closed:
		n.close()
		n, err = nil, errShuttingDown
	case err == nil:
		s.sites[name] = n
	}
	p.n, p.err = n, err
	s.mu.Unlock()
	close(p.done)
	return n, err
}

// siteNodeHandler is the handler for site name's node ts. With
// RequireViewGrant, the node checks each caller's view grant with its own
// WhoIs, so the grant's dst is the site node.
func (s *Server) siteNodeHandler(ts *tsnet.Server, name string) (http.Handler, error) {
	// A public site's Funnel requests skip the view check, which siteHandler
	// does for requests from the Funnel listener (see fromFunnel): they
	// have no tailnet identity to check. Tailnet requests are still checked.
	if !s.cfg.RequireViewGrant {
		return siteHandler(s.cfg.Store, name, nil), nil
	}
	lc, err := ts.LocalClient()
	if err != nil {
		return nil, err
	}
	return siteHandler(s.cfg.Store, name, newViewGate(name, s.cfg.Capability, lc.WhoIs)), nil
}

// siteDeployed brings up the node for a site deployed outside the API.
func (s *Server) siteDeployed(name, deployment string, meta *store.Meta) {
	by := ""
	if meta != nil {
		by = meta.DeployedBy
	}
	s.record(audit.ActionDeploy, name, deployment, by, meta)
	if _, err := s.ensureSite(name); err != nil {
		log.Printf("site %s: deployed, but its tailnet node failed to start: %v", name, err)
	}
}

// removeSite logs the site's node out, deletes its device from the tailnet
// and deletes its state.
// If the node is still starting, removeSite cancels the startup and waits
// for it, so a deleted site never ends up with a running node. If the node
// isn't running, the device is the one recorded in its state.
func (s *Server) removeSite(name string) {
	s.mu.Lock()
	n := s.sites[name]
	delete(s.sites, name)
	p := s.starting[name]
	if p != nil {
		p.removed = true
		p.cancel()
	}
	s.mu.Unlock()
	if p != nil {
		<-p.done
		n = p.orphan // nil if the node didn't come up
	}
	hostname := s.cfg.SitePrefix + name
	dir := filepath.Join(s.cfg.StateDir, hostname)
	if n == nil {
		// The name may be anything a caller asked to delete, so make sure
		// dir is a site's state and not, say, the control plane's.
		if !s.validSiteName(name) {
			return
		}
		if _, err := os.Stat(dir); err != nil {
			return // never had a node
		}
		s.deleteDevice(name, hostname, recordedDevice(dir))
		_ = os.RemoveAll(dir)
		return
	}
	n.logout(name)
	s.deleteDevice(name, hostname, n.deviceID)
	n.close()
	_ = os.RemoveAll(dir)
}

// logout expires the node's key, after making sure n.deviceID is current:
// once logged out, the node no longer knows it. Nodes from a test starter
// have no tsnet server.
func (n *node) logout(site string) {
	if n.ts == nil {
		return
	}
	if id := tsDeviceID(n.ts); id != "" {
		n.deviceID = id
	}
	lc, err := n.ts.LocalClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := lc.Logout(ctx); err != nil {
		log.Printf("site %s: logout: %v", site, err)
	}
}

// --- control plane ---

func (s *Server) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/sites", s.handleList)
	mux.HandleFunc("GET /api/whoami", s.handleWhoami)
	mux.HandleFunc("GET /api/audit", s.handleAudit)
	mux.HandleFunc("GET /sites/{name}", s.handleSitePage)
	mux.HandleFunc("POST /api/sites/{name}/deploy", s.handleDeploy)
	mux.HandleFunc("GET /api/sites/{name}/deployments", s.handleDeployments)
	mux.HandleFunc("POST /api/sites/{name}/rollback", s.handleRollback)
	mux.HandleFunc("DELETE /api/sites/{name}", s.handleDelete)
	mux.HandleFunc("POST /api/sites/{name}/publish", s.handlePublish)
	mux.HandleFunc("POST /api/sites/{name}/unpublish", s.handleUnpublish)
	// The whole mux, so routes added later are covered too. Callers are
	// identified by source address, so without this any page a deployer
	// opens could deploy as them. It rejects state-changing requests whose
	// Sec-Fetch-Site isn't same-origin or none (same-site included: every
	// site on the tailnet is same-site with the control plane), or, without
	// that header, whose Origin isn't the Host. Requests with neither (the
	// CLI, curl, the Action) pass. No trusted origins, no CORS: the failing
	// preflight is what keeps DELETE out of reach.
	// controlMiddleware is outermost so 403s get the baseline headers too.
	return s.controlMiddleware(http.NewCrossOriginProtection().Handler(mux))
}

// controlMiddleware sets the control plane's baseline response headers and
// the default read deadline for each request (see controlBodyTimeout).
// The pages use one inline <style> and no scripts; no-referrer keeps the
// control plane's hostname from the hosts of the commit and run links the
// index shows.
func (s *Server) controlMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		hd.Set("Strict-Transport-Security", "max-age=31536000")
		setReadDeadline(w, s.bodyTimeout)
		h.ServeHTTP(w, r)
	})
}

type siteInfo struct {
	store.Site
	URL        string `json:"url,omitempty"`
	PublicLive bool   `json:"public_live"` // Funnel listener is up
}

func (s *Server) siteInfos() ([]siteInfo, error) {
	sites, err := s.cfg.Store.Sites()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]siteInfo, 0, len(sites))
	for _, site := range sites {
		si := siteInfo{Site: site}
		if n, ok := s.sites[site.Name]; ok {
			si.URL = "https://" + n.fqdn
			// Public is the stored setting; PublicLive says whether Funnel
			// is actually up (it isn't if enabling it failed at startup).
			si.PublicLive = n.isPublic()
		}
		out = append(out, si)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// visibleSiteInfos is siteInfos without the sites r's caller can't see.
func (s *Server) visibleSiteInfos(r *http.Request) ([]siteInfo, error) {
	infos, err := s.siteInfos()
	if err != nil {
		return nil, err
	}
	visible := s.controlVisible(r)
	return slices.DeleteFunc(infos, func(si siteInfo) bool { return !visible(si.Name) }), nil
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	infos, err := s.visibleSiteInfos(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, infos)
}

var indexTmpl = template.Must(template.New("index").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>tspages</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:48rem;margin:3rem auto;padding:0 1rem}
table{width:100%;border-collapse:collapse}td,th{text-align:left;padding:.4rem;border-bottom:1px solid #ddd}
code{font-size:.9em}</style></head><body>
<h1>tspages</h1>
{{if .}}<table><tr><th>Site</th><th>Source</th><th>Updated</th><th>Access</th></tr>
{{range .}}{{$dep := .Deployment}}<tr><td>{{if .URL}}<a href="{{.URL}}">{{.Name}}</a>{{else}}{{.Name}} (starting){{end}}
<br><small><a href="/sites/{{.Name}}">history</a></small></td>
<td>{{with .Meta}}{{if .CommitURL}}<a href="{{.CommitURL}}"><code>{{.ShortCommit}}</code></a>{{end}}
{{if .Ref}}<code>{{.Ref}}</code>{{end}}{{if .RunURL}} · <a href="{{.RunURL}}">run</a>{{end}}
{{if .DeployedBy}}<br><small>by {{.DeployedBy}}</small>{{end}}{{else}}<code>{{$dep}}</code>{{end}}</td>
<td>{{.UpdatedAt.Format "2006-01-02 15:04 MST"}}</td>
<td>{{if .PublicLive}}<strong>public</strong>{{else if .Public}}<strong>public</strong> (Funnel down){{else}}tailnet{{end}}</td></tr>{{end}}
</table>{{else}}<p>No sites yet. Deploy one with <code>tspages deploy ./dist --site hello</code>.</p>{{end}}
</body></html>`))

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	infos, err := s.visibleSiteInfos(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = indexTmpl.Execute(w, infos)
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	id, err := s.identify(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	writeJSON(w, http.StatusOK, id)
}

type deployResponse struct {
	Site       string `json:"site"`
	Deployment string `json:"deployment"`
	URL        string `json:"url,omitempty"`
	Warning    string `json:"warning,omitempty"`
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.validSiteName(name) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid site name %q", name))
		return
	}
	who, err := s.authorize(r, audit.ActionDeploy, name)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	if s.refuseManaged(w, name, "deployed") {
		return
	}
	meta := metaFromHeaders(r.Header)
	meta.DeployedBy = who
	id, err := s.storeDeploy(w, r, name, meta)
	if errors.Is(err, store.ErrSiteLimit) {
		writeError(w, http.StatusConflict, denied(r, audit.ActionDeploy, name, who, err))
		return
	} else if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	log.Printf("deploy site=%s deployment=%s by=%s", name, id, who)
	s.record(audit.ActionDeploy, name, id, who, meta)

	resp := deployResponse{Site: name, Deployment: id}
	if n, err := s.ensureSite(name); err != nil {
		resp.Warning = "deployed, but the site's tailnet node failed to start: " + err.Error()
	} else {
		resp.URL = "https://" + n.fqdn
	}
	writeJSON(w, http.StatusOK, resp)
}

// storeDeploy waits for the store to admit the deploy, then reads the
// upload into it.
func (s *Server) storeDeploy(w http.ResponseWriter, r *http.Request, name string, meta *store.Meta) (string, error) {
	// No read deadline while waiting: on HTTP/2 one that passes fails the
	// body for good, even if it is extended later.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	release, err := s.cfg.Store.Admit(r.Context(), name)
	if err != nil {
		// net/http may still drain some of the body after the response.
		setReadDeadline(w, s.bodyTimeout)
		return "", err
	}
	defer release()
	setReadDeadline(w, s.deployTimeout) // uploads can take minutes
	return s.cfg.Store.Deploy(name, http.MaxBytesReader(w, r.Body, s.cfg.MaxUpload), meta)
}

func (s *Server) handleDeployments(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.controlVisible(r)(name) {
		writeError(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	deps, err := s.cfg.Store.Deployments(name)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, deps)
}

type rollbackRequest struct {
	Deployment string `json:"deployment"`
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.validSiteName(name) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid site name %q", name))
		return
	}
	who, err := s.authorize(r, audit.ActionRollback, name)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	var req rollbackRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("parsing request body: %w", err))
		return
	}
	id, err := s.cfg.Store.Rollback(name, req.Deployment)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrDeploymentNotFound):
		writeError(w, http.StatusNotFound, err)
		return
	case errors.Is(err, store.ErrNoPrevious):
		writeError(w, http.StatusConflict, err)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	log.Printf("rollback site=%s deployment=%s by=%s", name, id, who)
	s.record(audit.ActionRollback, name, id, who, s.findDeployment(name, id).Meta)

	resp := deployResponse{Site: name, Deployment: id}
	if n, err := s.ensureSite(name); err != nil {
		resp.Warning = "rolled back, but the site's tailnet node failed to start: " + err.Error()
	} else {
		resp.URL = "https://" + n.fqdn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	who, err := s.authorize(r, audit.ActionDelete, name)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	if s.refuseManaged(w, name, "deleted") {
		return
	}
	live := s.findDeployment(name, "")
	s.removeSite(name)
	if err := s.cfg.Store.Delete(name); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	log.Printf("delete site=%s by=%s", name, who)
	s.record(audit.ActionDelete, name, live.ID, who, live.Meta)
	w.WriteHeader(http.StatusNoContent)
}

// refuseManaged writes a 409 and returns true if site is deployed from a
// branch by sites.yaml, so it can't be deployed or deleted by hand.
func (s *Server) refuseManaged(w http.ResponseWriter, site, verb string) bool {
	if s.cfg.ManagedBy == nil {
		return false
	}
	by := s.cfg.ManagedBy(site)
	if by == "" {
		return false
	}
	writeError(w, http.StatusConflict, fmt.Errorf("site %s is managed by sites.yaml (%s) and can't be %s through the API; push to the branch or edit sites.yaml (rollback still works)", site, by, verb))
	return true
}

func (s *Server) validSiteName(name string) bool {
	return store.ValidName(name) && s.cfg.SitePrefix+name != s.cfg.ControlHost
}

// --- auth ---

// capRule is the value of the tspages capability in a tailnet grant.
// Entries are site names or path.Match globs. "deploy" allows deploys,
// rollbacks and deletes; "view" allows reading the site when the server
// runs with -require-view-grant; "public" allows publishing it on Funnel:
//
//	"app": {"<capability>": [{"deploy": ["docs", "docs-pr-*"], "view": ["*"], "public": ["docs"]}]}
type capRule struct {
	Deploy []string `json:"deploy"`
	View   []string `json:"view"`
	Public []string `json:"public,omitempty"`
}

// capRules parses the grants of capability in a WhoIs CapMap.
func capRules(cm tailcfg.PeerCapMap, capability string) ([]capRule, error) {
	return tailcfg.UnmarshalCapJSON[capRule](cm, tailcfg.PeerCapability(capability))
}

type identity struct {
	Login  string    `json:"login"`
	Node   string    `json:"node"`
	Tagged bool      `json:"tagged"`
	Tags   []string  `json:"tags,omitempty"`
	Rules  []capRule `json:"rules"`
}

// name is the identity as logs and the audit trail record it. A tagged
// node is recorded by its tags, which the grant was given to, and then its
// self-chosen node name: "tag:ci (github-runner-1234)". Anyone else is
// recorded by login name.
func (id *identity) name() string {
	if !id.Tagged {
		if id.Login != "" {
			return id.Login
		}
		return id.Node
	}
	tags := strings.Join(id.Tags, ",")
	switch {
	case tags == "":
		return id.Node
	case id.Node == "":
		return tags
	}
	return tags + " (" + id.Node + ")"
}

// identityFromWhoIs maps a WhoIs response to the caller's identity and its
// grants of capability.
func identityFromWhoIs(who *apitype.WhoIsResponse, capability string) (*identity, error) {
	id := &identity{}
	if who.Node != nil {
		id.Node = who.Node.ComputedName
		id.Tagged = who.Node.IsTagged()
		id.Tags = slices.Clone(who.Node.Tags)
	}
	if who.UserProfile != nil && !id.Tagged {
		id.Login = who.UserProfile.LoginName
	}
	var err error
	id.Rules, err = capRules(who.CapMap, capability)
	if err != nil {
		return nil, fmt.Errorf("parsing %s grant: %w", capability, err)
	}
	return id, nil
}

func (s *Server) identify(r *http.Request) (*identity, error) {
	whoIs := s.whoIs
	if whoIs == nil {
		lc, err := s.control.ts.LocalClient()
		if err != nil {
			return nil, err
		}
		whoIs = lc.WhoIs
	}
	who, err := whoIs(r.Context(), r.RemoteAddr)
	if err != nil {
		return nil, fmt.Errorf("unknown peer: %w", err)
	}
	return identityFromWhoIs(who, s.cfg.Capability)
}

// authorize returns a printable identity if the caller may modify site
// (action is deploy, rollback or delete). A refusal is logged.
func (s *Server) authorize(r *http.Request, action, site string) (string, error) {
	id, err := s.identify(r)
	if err != nil {
		return "", denied(r, action, site, "", err)
	}
	who := id.name()
	for _, rule := range id.Rules {
		if matchAny(rule.Deploy, site) {
			return who, nil
		}
	}
	if id.Login != "" && slices.Contains(s.cfg.AllowUsers, id.Login) {
		return who, nil
	}
	return "", denied(r, action, site, who, fmt.Errorf("%s is not allowed to deploy %q (grant %s or use -allow-users)", who, site, s.cfg.Capability))
}

// authorizePublic returns a printable identity if the caller may publish or
// unpublish site (action). Only a grant's "public" list allows it;
// -allow-users does not, so making a site public is always an explicit
// policy decision. A refusal is logged.
func (s *Server) authorizePublic(r *http.Request, action, site string) (string, error) {
	id, err := s.identify(r)
	if err != nil {
		return "", denied(r, action, site, "", err)
	}
	who := id.name()
	for _, rule := range id.Rules {
		if matchAny(rule.Public, site) {
			return who, nil
		}
	}
	return "", denied(r, action, site, who, fmt.Errorf("%s is not allowed to make %q public (needs \"public\": [%q] in a %s grant)", who, site, site, s.cfg.Capability))
}

// denied logs a refused request and returns err. It goes to the process
// log only: audit.jsonl records successful changes and is never pruned, so
// callers without a grant must not be able to grow it. A caller WhoIs
// couldn't identify is logged by its address.
func denied(r *http.Request, action, site, who string, err error) error {
	if who == "" {
		who = r.RemoteAddr
	}
	log.Printf("denied action=%s site=%s by=%s: %v", action, site, who, err)
	return err
}

func matchAny(patterns []string, site string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, site); ok {
			return true
		}
	}
	return false
}

// Deploy-source headers. The CLI fills them from GitHub Actions env vars;
// any CI can set them.
const (
	hdrSourceURL = "X-Tspages-Source-Url"
	hdrCommit    = "X-Tspages-Commit"
	hdrRef       = "X-Tspages-Ref"
	hdrRunURL    = "X-Tspages-Run-Url"
)

var (
	commitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	refRE    = regexp.MustCompile(`^[\x21-\x7e]{1,255}$`)
)

// metaFromHeaders extracts deploy-source metadata, dropping malformed values.
func metaFromHeaders(h http.Header) *store.Meta {
	m := &store.Meta{
		SourceURL: httpsURL(h.Get(hdrSourceURL)),
		RunURL:    httpsURL(h.Get(hdrRunURL)),
	}
	if c := strings.ToLower(h.Get(hdrCommit)); commitRE.MatchString(c) {
		m.Commit = c
	}
	if r := h.Get(hdrRef); refRE.MatchString(r) {
		m.Ref = r
	}
	return m
}

func httpsURL(raw string) string {
	if len(raw) > 512 {
		return ""
	}
	u, err := url.Parse(raw)
	// Userinfo makes a link that reads as another host's:
	// https://github.com@evil.example/x goes to evil.example.
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return strings.TrimRight(u.String(), "/")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
