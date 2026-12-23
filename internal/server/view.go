package server

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"tailscale.com/client/tailscale/apitype"
)

// whoIsFunc resolves a request's remote address to a tailnet identity, as
// local.Client.WhoIs does. Tests substitute fakes.
type whoIsFunc func(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error)

// How long a site node remembers a WhoIs decision for a peer address.
// Denials expire sooner, so a newly added grant takes effect quickly.
const (
	viewAllowTTL   = 30 * time.Second
	viewDenyTTL    = 5 * time.Second
	viewCacheLimit = 4096
)

// viewGate decides whether a request may view one site: the caller needs a
// grant of the tspages capability whose "view" entries match the site,
//
//	"app": {"<capability>": [{"view": ["docs", "internal-*"]}]}
//
// Decisions are cached per peer IP for a short time, so most requests
// don't pay for a LocalAPI call.
type viewGate struct {
	site       string
	capability string
	whoIs      whoIsFunc
	now        func() time.Time // time.Now; tests override

	mu    sync.Mutex
	cache map[netip.Addr]viewDecision
}

type viewDecision struct {
	allowed bool
	expires time.Time
}

func newViewGate(site, capability string, whoIs whoIsFunc) *viewGate {
	return &viewGate{
		site:       site,
		capability: capability,
		whoIs:      whoIs,
		now:        time.Now,
		cache:      map[netip.Addr]viewDecision{},
	}
}

// allow reports whether r's caller may view the site.
func (g *viewGate) allow(r *http.Request) bool {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := ap.Addr()
	now := g.now()

	g.mu.Lock()
	d, ok := g.cache[ip]
	g.mu.Unlock()
	if ok && now.Before(d.expires) {
		return d.allowed
	}

	who, err := g.whoIs(r.Context(), r.RemoteAddr)
	if err != nil {
		// Unknown peer or a LocalAPI failure. Deny, but don't cache: a
		// transient error shouldn't lock a viewer out.
		return false
	}
	allowed := false
	if rules, err := capRules(who.CapMap, g.capability); err == nil {
		for _, rule := range rules {
			if matchAny(rule.View, g.site) {
				allowed = true
				break
			}
		}
	}
	ttl := viewDenyTTL
	if allowed {
		ttl = viewAllowTTL
	}
	g.store(ip, viewDecision{allowed: allowed, expires: now.Add(ttl)}, now)
	return allowed
}

func (g *viewGate) store(ip netip.Addr, d viewDecision, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.cache) >= viewCacheLimit {
		for k, v := range g.cache {
			if !now.Before(v.expires) {
				delete(g.cache, k)
			}
		}
		if len(g.cache) >= viewCacheLimit {
			clear(g.cache)
		}
	}
	g.cache[ip] = d
}

// forbidden is the response to a viewer without a grant. It carries no
// site content and no site headers.
func forbidden(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("403 Forbidden\n\nYour tailnet identity has no view grant for this site.\n"))
}
