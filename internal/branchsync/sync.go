package branchsync

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rosskukulinski/tspages/internal/store"
)

// DefaultAPI is the public GitHub REST API.
const DefaultAPI = "https://api.github.com"

// DeployedBy is recorded as the deployer of branch deployments.
const DeployedBy = "branch-sync"

// Syncer polls GitHub branches and deploys new heads.
type Syncer struct {
	Store    *store.Store
	Sites    []Site
	API      string        // REST API base URL; default DefaultAPI
	Token    string        // optional GitHub token (contents: read) for private repos
	Interval time.Duration // poll interval; default 60s
	MaxBytes int64         // max compressed tarball size; default 512 MiB
	Client   *http.Client  // default http.DefaultClient with a timeout

	// Deployed is called after a site is deployed, e.g. to start its node
	// and record the deploy in the audit log.
	Deployed func(site, deployment string, meta *store.Meta)
}

// Run polls every site until ctx is cancelled. Each site polls on its own,
// so one failing or slow site doesn't hold up the others.
func (s *Syncer) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, site := range s.Sites {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runSite(ctx, site)
		}()
	}
	wg.Wait()
}

func (s *Syncer) interval() time.Duration {
	if s.Interval <= 0 {
		return 60 * time.Second
	}
	return s.Interval
}

func (s *Syncer) runSite(ctx context.Context, site Site) {
	w := &watcher{s: s, site: site}
	t := time.NewTicker(s.interval())
	defer t.Stop()
	for {
		if err := w.poll(ctx); err != nil && ctx.Err() == nil {
			log.Printf("branch-sync site=%s repo=%s branch=%s: %v", site.Site, site.Repo, site.Branch, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// watcher is the per-site poll state.
type watcher struct {
	s    *Syncer
	site Site
	etag string // ETag of the last branch response we acted on
}

type branchResponse struct {
	Commit struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
	} `json:"commit"`
}

// poll checks the branch head once and deploys it if it isn't live.
func (w *watcher) poll(ctx context.Context) error {
	head, etag, err := w.head(ctx)
	if err != nil || head == nil {
		return err // nil head: 304 Not Modified
	}
	sha := strings.ToLower(head.Commit.SHA)
	if !validSHA(sha) {
		return fmt.Errorf("unexpected commit sha %q", head.Commit.SHA)
	}
	if w.live(sha) {
		w.etag = etag
		return nil
	}
	meta := &store.Meta{
		DeployedBy: DeployedBy,
		SourceURL:  sourceURL(head.Commit.HTMLURL, sha),
		Commit:     sha,
		Ref:        "refs/heads/" + w.site.Branch,
		Path:       w.site.Path,
	}
	id, err := w.deploy(ctx, sha, meta)
	if err != nil {
		return fmt.Errorf("deploying %s: %w", sha[:7], err)
	}
	// Only remember the ETag once the head is live, so failures retry.
	w.etag = etag
	log.Printf("deploy site=%s deployment=%s by=%s commit=%s", w.site.Site, id, DeployedBy, sha)
	if w.s.Deployed != nil {
		w.s.Deployed(w.site.Site, id, meta)
	}
	return nil
}

// live reports whether sha (at the configured path) is already deployed:
// either it's the site's current deployment, or it's the newest deployment
// branch-sync made and someone rolled back from it since. A rollback pins
// the site until the head moves. It reads the stored Meta, so it holds
// across restarts.
func (w *watcher) live(sha string) bool {
	deps, err := w.s.Store.Deployments(w.site.Site)
	if err != nil {
		return false
	}
	matches := func(m *store.Meta) bool {
		return m != nil && m.Commit == sha && m.Ref == "refs/heads/"+w.site.Branch && m.Path == w.site.Path
	}
	for _, d := range deps {
		if d.Current && matches(d.Meta) {
			return true
		}
	}
	for _, d := range deps { // newest first
		if d.Meta != nil && d.Meta.DeployedBy == DeployedBy {
			return matches(d.Meta)
		}
	}
	return false
}

func (w *watcher) api() string {
	if w.s.API == "" {
		return DefaultAPI
	}
	return strings.TrimRight(w.s.API, "/")
}

func (w *watcher) repoURL() string {
	owner, name, _ := strings.Cut(w.site.Repo, "/")
	return w.api() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

func (w *watcher) client() *http.Client {
	if w.s.Client != nil {
		return w.s.Client
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (w *watcher) request(ctx context.Context, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "tspages")
	if w.s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.s.Token)
	}
	return req, nil
}

// head fetches the branch head with a conditional request. It returns a nil
// response when the branch is unchanged since the last ETag.
func (w *watcher) head(ctx context.Context) (*branchResponse, string, error) {
	segs := strings.Split(w.site.Branch, "/")
	for i, p := range segs {
		segs[i] = url.PathEscape(p)
	}
	req, err := w.request(ctx, w.repoURL()+"/branches/"+strings.Join(segs, "/"))
	if err != nil {
		return nil, "", err
	}
	if w.etag != "" {
		req.Header.Set("If-None-Match", w.etag)
	}
	resp, err := w.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return nil, "", nil
	default:
		return nil, "", apiError("branch", resp)
	}
	var br branchResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&br); err != nil {
		return nil, "", fmt.Errorf("decoding branch: %w", err)
	}
	return &br, resp.Header.Get("ETag"), nil
}

func (w *watcher) maxBytes() int64 {
	if w.s.MaxBytes <= 0 {
		return 512 << 20
	}
	return w.s.MaxBytes
}

// deploy downloads the commit tarball, rewrites it to the site root and
// streams it into the store.
func (w *watcher) deploy(ctx context.Context, sha string, meta *store.Meta) (string, error) {
	// Before the download, so waiting doesn't use up the client's timeout.
	release, err := w.s.Store.Admit(ctx, w.site.Site)
	if err != nil {
		return "", err
	}
	defer release()
	req, err := w.request(ctx, w.repoURL()+"/tarball/"+sha)
	if err != nil {
		return "", err
	}
	resp, err := w.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", apiError("tarball", resp)
	}
	body := &limitReader{r: resp.Body, n: w.maxBytes()}

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := rewrite(pw, body, w.site.Path)
		pw.CloseWithError(err)
		done <- err
	}()
	id, err := w.s.Store.Deploy(w.site.Site, pr, meta)
	pr.CloseWithError(errors.New("deploy finished")) // unblock the writer if Deploy stopped early
	if rerr := <-done; rerr != nil && err == nil {
		err = rerr
	}
	return id, err
}

// rewrite copies a GitHub tarball to w as a .tar.gz rooted at sub: it drops
// the archive's top-level "<owner>-<repo>-<sha>/" directory and, when sub is
// set, everything outside sub. Only regular files and directories are kept.
func rewrite(w io.Writer, r io.Reader, sub string) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("tarball is not gzip: %w", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)
	prefix := ""
	if sub != "" {
		prefix = sub + "/"
	}
	found := sub == ""
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tarball: %w", err)
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			continue
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		_, rel, ok := strings.Cut(name, "/") // drop the top-level directory
		if !ok {
			continue
		}
		if prefix != "" {
			if rel == sub && h.Typeflag == tar.TypeDir {
				found = true
				continue
			}
			if !strings.HasPrefix(rel, prefix) {
				continue
			}
			found = true
			rel = strings.TrimPrefix(rel, prefix)
		}
		if rel == "" {
			continue
		}
		nh := &tar.Header{Name: rel, Typeflag: h.Typeflag, Mode: 0o644, ModTime: h.ModTime}
		if h.Typeflag == tar.TypeDir {
			nh.Name += "/"
			nh.Mode = 0o755
		} else {
			nh.Size = h.Size
		}
		if err := tw.WriteHeader(nh); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	}
	if !found {
		return fmt.Errorf("directory %q not found in the branch", sub)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gzw.Close()
}

// limitReader fails, rather than truncating, past n bytes.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n < 0 {
		return 0, errors.New("tarball exceeds the size limit")
	}
	if int64(len(p)) > l.n+1 {
		p = p[:l.n+1]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	if l.n < 0 {
		return 0, errors.New("tarball exceeds the size limit")
	}
	return n, err
}

func apiError(what string, resp *http.Response) error {
	var body struct {
		Message string `json:"message"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	msg := resp.Status
	if body.Message != "" {
		msg += ": " + body.Message
	}
	if resp.StatusCode == http.StatusNotFound {
		msg += " (private repo? set TSPAGES_GITHUB_TOKEN)"
	}
	return fmt.Errorf("GitHub %s: %s", what, msg)
}

func validSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// sourceURL derives the repository web URL from a commit's html_url
// (https://github.com/o/r/commit/<sha>), so GHES links point at the right host.
func sourceURL(commitURL, sha string) string {
	base, ok := strings.CutSuffix(commitURL, "/commit/"+sha)
	if !ok || len(base) > 512 {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return base
}
