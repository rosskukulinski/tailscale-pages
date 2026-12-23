package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/tsnet"

	"github.com/rosskukulinski/tspages/internal/audit"
	"github.com/rosskukulinski/tspages/internal/store"
)

// Public sites are served on Tailscale Funnel as well as the tailnet. Only
// site nodes ever get a Funnel listener; the control plane never does.
//
// A site node always has its tailnet TLS listener on :443. Publishing adds
// a second, Funnel-only listener on the same port (tsnet keys listeners by
// port and tailnet/Funnel, so the two coexist) serving the same handler.
// Unpublishing closes it. Neither restarts the node.
//
// Funnel requests carry no tailnet identity: WhoIs fails for them. The
// Funnel server marks each connection (funnelConnKey), and siteHandler
// skips the view check for marked requests. Tailnet requests to a public
// site are still checked. Clients can't set the mark: it is a context
// value set only by the Funnel http.Server.

// funnelPolicyHint is appended to errors caused by a tailnet policy
// without the funnel node attribute.
const funnelPolicyHint = `the tailnet policy must give site nodes the "funnel" node attribute: ` +
	`"nodeAttrs": [{"target": ["tag:pages"], "attr": ["funnel"]}]`

type funnelConnKey struct{}

// fromFunnel reports whether r arrived on a site's Funnel listener.
func fromFunnel(r *http.Request) bool {
	v, _ := r.Context().Value(funnelConnKey{}).(bool)
	return v
}

// tsnetListenFunnel opens a Funnel-only listener on :443 of n's tsnet node.
func tsnetListenFunnel(n *node) (net.Listener, error) {
	return n.ts.ListenFunnel("tcp", ":443", tsnet.FunnelOnly())
}

// tsnetCloseFunnel closes ln and makes sure the node's serve config no
// longer allows Funnel. Closing ln does that itself only when ln was the
// listener that turned it on, which isn't the case if a previous process
// exited without cleaning up.
func tsnetCloseFunnel(n *node, ln net.Listener) error {
	err := ln.Close()
	lc, lerr := n.ts.LocalClient()
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sc, lerr := lc.GetServeConfig(ctx)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	hp := ipn.HostPort(n.fqdn + ":443")
	if sc != nil && sc.AllowFunnel[hp] {
		delete(sc.AllowFunnel, hp)
		lerr = lc.SetServeConfig(ctx, sc)
	}
	return errors.Join(err, lerr)
}

// setFunnel turns n's Funnel listener on or off. It is a no-op if it is
// already in that state.
func (s *Server) setFunnel(n *node, on bool) error {
	n.funnelMu.Lock()
	defer n.funnelMu.Unlock()
	if on == (n.funnelLn != nil) {
		return nil
	}
	if !on {
		err := s.closeFunnel(n, n.funnelLn)
		_ = n.funnelSrv.Close() // drops public connections in flight
		n.funnelLn, n.funnelSrv = nil, nil
		return err
	}
	ln, err := s.listenFunnel(n)
	if err != nil {
		// tsnet's message for this case (ipn.NodeCanFunnel) names the
		// missing attribute but not where to add it.
		if strings.Contains(err.Error(), `"funnel" node attribute`) {
			err = fmt.Errorf("%w; %s", err, funnelPolicyHint)
		}
		return fmt.Errorf("enabling Funnel on %s: %w", n.hostname, err)
	}
	// The node's own handler: same rules, headers and gzip. Same timeouts
	// as the tailnet site server, which matter most here: anyone on the
	// internet can open connections.
	hs := newHTTPServer(n.handler, siteTimeouts)
	hs.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, funnelConnKey{}, true)
	}
	go hs.Serve(ln)
	n.funnelLn, n.funnelSrv = ln, hs
	return nil
}

// isPublic reports whether n is currently serving on Funnel.
func (n *node) isPublic() bool {
	n.funnelMu.Lock()
	defer n.funnelMu.Unlock()
	return n.funnelLn != nil
}

// runningSite returns the site's node, waiting for it if it is starting
// (the start may restore Funnel from the setting read before an
// unpublish), or nil if there is none.
func (s *Server) runningSite(name string) *node {
	s.mu.Lock()
	n, ok := s.sites[name]
	p := s.starting[name]
	s.mu.Unlock()
	if ok {
		return n
	}
	if p != nil {
		<-p.done
		return p.n
	}
	return nil
}

// restoreFunnel re-enables Funnel on a freshly started site node if the
// site is public. Failures are logged; the site stays up on the tailnet.
func (s *Server) restoreFunnel(name string, n *node) {
	cfg, err := s.cfg.Store.Settings(name)
	if err != nil || !cfg.Public {
		return
	}
	if err := s.setFunnel(n, true); err != nil {
		log.Printf("site %s: public, but %v", name, err)
		return
	}
	log.Printf("site %s: public on Funnel", name)
}

type publishResponse struct {
	Site   string `json:"site"`
	Public bool   `json:"public"`
	URL    string `json:"url,omitempty"`
}

func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	s.setPublic(w, r, true)
}

func (s *Server) handleUnpublish(w http.ResponseWriter, r *http.Request) {
	s.setPublic(w, r, false)
}

func (s *Server) setPublic(w http.ResponseWriter, r *http.Request, public bool) {
	name := r.PathValue("name")
	if !s.validSiteName(name) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid site name %q", name))
		return
	}
	action := audit.ActionUnpublish
	if public {
		action = audit.ActionPublish
	}
	who, err := s.authorizePublic(r, action, name)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	prev, err := s.cfg.Store.Settings(name)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Errorf("site %q: %w", name, err))
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if public {
		// Listen first, so a policy without the funnel attribute fails
		// the request instead of recording a site that isn't reachable.
		n, err := s.ensureSite(name)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, fmt.Errorf("site's tailnet node is not running: %w", err))
			return
		}
		if err := s.setFunnel(n, true); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		if err := s.cfg.Store.SetPublic(name, true); err != nil {
			_ = s.setFunnel(n, false)
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		log.Printf("publish site=%s by=%s", name, who)
		if !prev.Public {
			s.record(audit.ActionPublish, name, s.findDeployment(name, "").ID, who, nil)
		}
		writeJSON(w, http.StatusOK, publishResponse{Site: name, Public: true, URL: "https://" + n.fqdn})
		return
	}

	// Record first, so a restart can't re-publish a site whose listener
	// we closed.
	if err := s.cfg.Store.SetPublic(name, false); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	resp := publishResponse{Site: name}
	if n := s.runningSite(name); n != nil {
		if err := s.setFunnel(n, false); err != nil {
			log.Printf("site %s: closing Funnel: %v", name, err)
		}
		resp.URL = "https://" + n.fqdn
	}
	log.Printf("unpublish site=%s by=%s", name, who)
	if prev.Public {
		s.record(audit.ActionUnpublish, name, s.findDeployment(name, "").ID, who, nil)
	}
	writeJSON(w, http.StatusOK, resp)
}
