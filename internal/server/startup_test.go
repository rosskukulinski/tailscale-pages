package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"tailscale.com/tsnet"

	"github.com/rosskukulinski/tspages/internal/store"
)

// fakeStarter stands in for tsnet node startup. Hosts with a gate block
// until the gate is closed (or, unless ignoreCancel, the context ends).
type fakeStarter struct {
	ignoreCancel bool

	mu       sync.Mutex
	gates    map[string]chan struct{}
	entered  chan string // receives each hostname as its startup begins
	calls    map[string]int
	inflight int
	peak     int
	closed   map[string]chan struct{} // closed when the node is shut down
	devices  map[string]string        // hostname -> device ID of its node
}

func newFakeStarter(blocked ...string) *fakeStarter {
	f := &fakeStarter{
		gates:   map[string]chan struct{}{},
		entered: make(chan string, 100),
		calls:   map[string]int{},
		closed:  map[string]chan struct{}{},
	}
	for _, h := range blocked {
		f.gates[h] = make(chan struct{})
	}
	return f
}

// start builds the node's handler with a nil tsnet server, which works
// only when RequireViewGrant is off (as in these tests).
func (f *fakeStarter) start(ctx context.Context, hostname string, mkHandler func(*tsnet.Server) (http.Handler, error)) (*node, error) {
	f.mu.Lock()
	f.calls[hostname]++
	f.inflight++
	f.peak = max(f.peak, f.inflight)
	gate := f.gates[hostname]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()
	f.entered <- hostname

	if gate != nil {
		cancelled := ctx.Done()
		if f.ignoreCancel {
			cancelled = nil
		}
		select {
		case <-gate:
		case <-cancelled:
			return nil, ctx.Err()
		}
	}
	h, err := mkHandler(nil)
	if err != nil {
		return nil, err
	}
	hs := &http.Server{Handler: h}
	done := make(chan struct{})
	hs.RegisterOnShutdown(func() { close(done) })
	f.mu.Lock()
	f.closed[hostname] = done
	f.mu.Unlock()
	return &node{hostname: hostname, fqdn: hostname + ".example.ts.net", deviceID: f.devices[hostname], handler: h, servers: []*http.Server{hs}}, nil
}

func (f *fakeStarter) release(hostname string) { close(f.gates[hostname]) }

func (f *fakeStarter) callCount(hostname string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[hostname]
}

// waitEntered waits until each of hosts has begun starting.
func (f *fakeStarter) waitEntered(t *testing.T, hosts ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, h := range hosts {
		want[h] = true
	}
	for len(want) > 0 {
		select {
		case h := <-f.entered:
			delete(want, h)
		case <-time.After(5 * time.Second):
			t.Fatalf("startup never began for %v", want)
		}
	}
}

// waitEnteredN waits until n more startups have begun.
func (f *fakeStarter) waitEnteredN(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-f.entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d startups began", i, n)
		}
	}
}

// waitClosed waits until the node started for hostname has been shut down.
func (f *fakeStarter) waitClosed(t *testing.T, hostname string) {
	t.Helper()
	f.mu.Lock()
	done := f.closed[hostname]
	f.mu.Unlock()
	if done == nil {
		t.Fatalf("no node was started for %s", hostname)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("node %s was never closed", hostname)
	}
}

func deploySites(t *testing.T, st *store.Store, names ...string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("hi")
	if err := tw.WriteHeader(&tar.Header{Name: "index.html", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write(body)
	tw.Close()
	gz.Close()
	for _, n := range names {
		if _, err := st.Deploy(n, bytes.NewReader(buf.Bytes()), nil); err != nil {
			t.Fatal(err)
		}
	}
}

func newTestServer(t *testing.T, f *fakeStarter, sites ...string) *Server {
	t.Helper()
	st := &store.Store{Root: t.TempDir()}
	deploySites(t, st, sites...)
	s := New(Config{Store: st, StateDir: t.TempDir(), ControlHost: "pages", SitePrefix: "p-",
		DeleteDevice: func(context.Context, string) error { return nil }})
	s.startNode = f.start
	s.ctx = t.Context()
	return s
}

// waitFor polls cond until it holds, failing the test after 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// within fails the test if fn doesn't return within d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

type result struct {
	n   *node
	err error
}

func ensureAsync(s *Server, name string) chan result {
	ch := make(chan result, 1)
	go func() {
		n, err := s.ensureSite(name)
		ch <- result{n, err}
	}()
	return ch
}

func await(t *testing.T, ch chan result) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("ensureSite never returned")
		return result{}
	}
}

func TestEnsureSiteDoesNotHoldLock(t *testing.T) {
	f := newFakeStarter("p-slow")
	s := newTestServer(t, f, "slow", "fast")

	slow1 := ensureAsync(s, "slow")
	f.waitEntered(t, "p-slow")
	slow2 := ensureAsync(s, "slow")

	within(t, time.Second, "siteInfos", func() {
		infos, err := s.siteInfos()
		if err != nil {
			t.Error(err)
			return
		}
		for _, si := range infos {
			if si.Name == "slow" && si.URL != "" {
				t.Errorf("slow site has URL %q while starting", si.URL)
			}
		}
	})

	fast := await(t, ensureAsync(s, "fast"))
	if fast.err != nil || fast.n.fqdn != "p-fast.example.ts.net" {
		t.Fatalf("fast site: %+v", fast)
	}

	f.release("p-slow")
	r1, r2 := await(t, slow1), await(t, slow2)
	if r1.err != nil || r2.err != nil {
		t.Fatalf("slow site: %v, %v", r1.err, r2.err)
	}
	if r1.n != r2.n {
		t.Fatal("concurrent ensureSite calls got different nodes")
	}
	if n := f.callCount("p-slow"); n != 1 {
		t.Fatalf("slow site started %d times, want 1", n)
	}

	// Now running: further calls return it without starting again.
	if n, err := s.ensureSite("slow"); err != nil || n != r1.n {
		t.Fatalf("ensureSite after start: %v, %v", n, err)
	}
	if n := f.callCount("p-slow"); n != 1 {
		t.Fatalf("slow site started %d times, want 1", n)
	}
	infos, _ := s.siteInfos()
	for _, si := range infos {
		if si.URL == "" {
			t.Errorf("site %s has no URL after startup", si.Name)
		}
	}
}

func TestEnsureSiteFailureIsRetried(t *testing.T) {
	f := newFakeStarter("p-flaky")
	s := newTestServer(t, f, "flaky")
	ctx, cancel := context.WithCancel(t.Context())
	s.ctx = ctx
	ch := ensureAsync(s, "flaky")
	f.waitEntered(t, "p-flaky")
	cancel()
	if r := await(t, ch); r.err == nil {
		t.Fatal("expected startup error")
	}

	s.ctx = t.Context()
	f.release("p-flaky")
	if _, err := s.ensureSite("flaky"); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if n := f.callCount("p-flaky"); n != 2 {
		t.Fatalf("started %d times, want 2", n)
	}
}

func TestRemoveSiteDuringStartup(t *testing.T) {
	for _, ignoreCancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignoreCancel=%v", ignoreCancel), func(t *testing.T) {
			f := newFakeStarter("p-doomed")
			f.ignoreCancel = ignoreCancel
			s := newTestServer(t, f, "doomed")
			// Stand in for the state tsnet writes while starting.
			stateDir := filepath.Join(s.cfg.StateDir, "p-doomed")
			if err := os.MkdirAll(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}

			ch := ensureAsync(s, "doomed")
			f.waitEntered(t, "p-doomed")
			removed := make(chan struct{})
			go func() { s.removeSite("doomed"); close(removed) }()

			if ignoreCancel {
				// The node comes up anyway; removeSite must wait for it
				// and close it. Release it only once removeSite has
				// marked the start removed.
				waitFor(t, "removeSite to mark the start", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					p := s.starting["doomed"]
					return p != nil && p.removed
				})
				select {
				case <-removed:
					t.Fatal("removeSite returned before the starting node finished")
				case <-time.After(50 * time.Millisecond):
				}
				f.release("p-doomed")
			}
			if r := await(t, ch); !errors.Is(r.err, errSiteRemoved) || r.n != nil {
				t.Fatalf("ensureSite = %+v, want errSiteRemoved", r)
			}
			select {
			case <-removed:
			case <-time.After(5 * time.Second):
				t.Fatal("removeSite never returned")
			}
			if ignoreCancel {
				f.waitClosed(t, "p-doomed")
			}
			if _, err := os.Stat(stateDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("state dir left behind: %v", err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.sites) != 0 || len(s.starting) != 0 {
				t.Fatalf("leaked node: sites=%v starting=%v", s.sites, s.starting)
			}
		})
	}
}

func TestRunStartsSitesConcurrently(t *testing.T) {
	var names, hosts []string
	for i := range maxConcurrentStarts + 2 {
		names = append(names, fmt.Sprintf("s%d", i))
		hosts = append(hosts, fmt.Sprintf("p-s%d", i))
	}
	f := newFakeStarter(hosts...)
	s := newTestServer(t, f, names...)
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()

	f.waitEntered(t, "pages")              // control plane first
	f.waitEnteredN(t, maxConcurrentStarts) // any of them, in any order
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	inflight := f.inflight
	f.mu.Unlock()
	if inflight != maxConcurrentStarts {
		t.Fatalf("%d sites starting at once, want %d", inflight, maxConcurrentStarts)
	}

	// The control plane answers while sites are starting.
	within(t, time.Second, "siteInfos", func() { _, _ = s.siteInfos() })

	// Releasing every site brings them all up, never more than the limit
	// at a time.
	for _, h := range hosts {
		f.release(h)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		up := len(s.sites)
		s.mu.Unlock()
		if up == len(names) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d sites up", up, len(names))
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	peak := f.peak
	f.mu.Unlock()
	if peak > maxConcurrentStarts+1 { // +1: the control plane
		t.Fatalf("peak concurrent starts %d", peak)
	}

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	for _, h := range append(hosts, "pages") {
		f.waitClosed(t, h)
	}
}

func TestRunShutdownDuringStartup(t *testing.T) {
	f := newFakeStarter("p-late")
	f.ignoreCancel = true // the node comes up after shutdown began
	s := newTestServer(t, f, "late")
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()
	f.waitEntered(t, "pages", "p-late")

	cancel()
	// Release the node only once shutdown has begun.
	waitFor(t, "shutdown to begin", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.closed
	})
	select {
	case <-runErr:
		t.Fatal("Run returned while a node was still starting")
	case <-time.After(50 * time.Millisecond):
	}
	f.release("p-late")
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	f.waitClosed(t, "p-late")
	if _, err := s.ensureSite("late"); !errors.Is(err, errShuttingDown) {
		t.Fatalf("ensureSite after shutdown: %v", err)
	}
}

// The branch-sync poller stops before any node is closed, and a deploy it
// reports during shutdown doesn't start a node.
func TestRunShutdownStopsBranchSyncFirst(t *testing.T) {
	f := newFakeStarter()
	s := newTestServer(t, f, "live") // "synced" arrives via the poller
	pollerErr := make(chan string, 1)
	s.cfg.BranchSync = func(ctx context.Context, deployed func(string, string, *store.Meta)) {
		<-ctx.Done()
		f.mu.Lock()
		liveClosed := f.closed["p-live"]
		f.mu.Unlock()
		select {
		case <-liveClosed:
			pollerErr <- "a site node was closed before the poller returned"
			return
		default:
		}
		deployed("synced", "d1", &store.Meta{DeployedBy: "branch-sync"})
		pollerErr <- ""
	}
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()

	// Wait for "live" to be up.
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		_, up := s.sites["live"]
		s.mu.Unlock()
		if up {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("live site never came up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if msg := <-pollerErr; msg != "" {
		t.Fatal(msg)
	}
	if n := f.callCount("p-synced"); n != 0 {
		t.Fatalf("poller's deploy during shutdown started a node (%d starts)", n)
	}
	f.waitClosed(t, "p-live")
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sites["synced"]; ok {
		t.Fatal("poller's site was added after shutdown")
	}
	if len(s.starting) != 0 {
		t.Fatalf("starts left in flight: %v", s.starting)
	}
}
