// Package store manages site deployments on disk.
//
// Layout:
//
//	<root>/sites/<name>/deployments/<id>/...   immutable deployment trees
//	<root>/sites/<name>/current -> deployments/<id>   atomically swapped symlink
//	<root>/sites/<name>/assets/<id>/...       manifest and gzip copies (manifest.go)
//	<root>/sites/<name>/site.json             site settings (public), kept across deploys
package store

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rosskukulinski/tspages/internal/rules"
)

const (
	currentLink  = "current"
	settingsFile = "site.json"
)

// ErrNotFound is returned when a site has no live deployment.
var ErrNotFound = errors.New("site not found")

// ErrSiteLimit is returned when a deploy would create a site beyond
// Store.MaxSites.
var ErrSiteLimit = errors.New("site limit reached")

// maxParallelDeploys bounds how many deploys Admit lets through at once.
// Each one may extract up to MaxBytes and gzip it.
const maxParallelDeploys = 4

// Site names double as tailnet hostnames, so they follow DNS label rules.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidName reports whether name is usable as a site name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Store is a directory of sites. The zero value is not usable; set Root.
type Store struct {
	Root     string
	Keep     int   // deployments retained per site (including current); default 3
	MaxBytes int64 // max extracted size of one deployment; default 1 GiB
	MaxFiles int   // max entries (files plus directories) in one deployment; default 100,000
	MaxSites int   // max sites with a live deployment; 0 means no limit

	slotsOnce sync.Once
	slots     chan struct{} // held by admitted deploys; see Admit

	// mu serializes issuing deployment IDs, renaming deployments into
	// place, symlink swaps and pruning. Holding it from ID to prune means
	// every deployment prune sees, other than current, has been live.
	mu sync.Mutex

	// afterExtract, if set, runs in Deploy once the upload is extracted and
	// checked, before the deployment gets its ID. Tests use it to line up
	// concurrent deploys.
	afterExtract func()

	mmu       sync.Mutex
	manifests map[string]*Manifest // by deployment dir
}

// Site describes a site's live deployment.
type Site struct {
	Name       string    `json:"name"`
	Deployment string    `json:"deployment"`
	UpdatedAt  time.Time `json:"updated_at"`
	Meta       *Meta     `json:"meta,omitempty"`
	Public     bool      `json:"public"`
}

// Settings are per-site settings that belong to the site rather than to a
// deployment. They are stored in <site>/site.json and survive deploys.
type Settings struct {
	Public bool `json:"public"` // served on Tailscale Funnel
}

// Meta records where a deployment came from. It is stored beside the
// deployment (deployments/<id>.json), never inside the served tree.
type Meta struct {
	DeployedBy string `json:"deployed_by,omitempty"`
	SourceURL  string `json:"source_url,omitempty"` // e.g. https://github.com/owner/repo
	Commit     string `json:"commit,omitempty"`
	Ref        string `json:"ref,omitempty"`
	RunURL     string `json:"run_url,omitempty"`
	Path       string `json:"path,omitempty"` // subdirectory of the commit deployed from a branch (sites.yaml)
}

// CommitURL links to the deployed commit when the source is known.
func (m *Meta) CommitURL() string {
	if m == nil || m.SourceURL == "" || m.Commit == "" {
		return ""
	}
	return m.SourceURL + "/commit/" + m.Commit
}

// ShortCommit is the first 7 characters of Commit.
func (m *Meta) ShortCommit() string {
	if m == nil {
		return ""
	}
	if len(m.Commit) > 7 {
		return m.Commit[:7]
	}
	return m.Commit
}

func (s *Store) sitesDir() string           { return filepath.Join(s.Root, "sites") }
func (s *Store) siteDir(name string) string { return filepath.Join(s.sitesDir(), name) }

func (s *Store) keep() int {
	if s.Keep < 1 {
		return 3
	}
	return s.Keep
}

func (s *Store) maxBytes() int64 {
	if s.MaxBytes <= 0 {
		return 1 << 30
	}
	return s.MaxBytes
}

func (s *Store) maxFiles() int {
	if s.MaxFiles <= 0 {
		return 100_000
	}
	return s.MaxFiles
}

// Current returns the directory holding the site's live deployment.
func (s *Store) Current(name string) (string, error) {
	if !ValidName(name) {
		return "", ErrNotFound
	}
	target, err := os.Readlink(filepath.Join(s.siteDir(name), currentLink))
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(s.siteDir(name), target), nil
}

// Sites lists every site with a live deployment, sorted by name.
func (s *Store) Sites() ([]Site, error) {
	entries, err := os.ReadDir(s.sitesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Site
	for _, e := range entries {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		link := filepath.Join(s.siteDir(e.Name()), currentLink)
		fi, err := os.Lstat(link)
		if err != nil {
			continue
		}
		target, err := os.Readlink(link)
		if err != nil {
			continue
		}
		id := filepath.Base(target)
		out = append(out, Site{
			Name:       e.Name(),
			Deployment: id,
			UpdatedAt:  fi.ModTime(),
			Meta:       readMeta(filepath.Join(s.siteDir(e.Name()), "deployments", id+".json")),
			Public:     s.readSettings(e.Name()).Public,
		})
	}
	return out, nil
}

// checkSiteLimit returns ErrSiteLimit if name is a new site and the store
// already holds MaxSites. Sites that exist can always be deployed, even when
// there are more than MaxSites of them.
func (s *Store) checkSiteLimit(name string) error {
	if s.MaxSites <= 0 {
		return nil
	}
	if _, err := s.Current(name); !errors.Is(err, ErrNotFound) {
		return err
	}
	entries, err := os.ReadDir(s.sitesDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		// A failed first deploy leaves a directory without a current link.
		if _, err := os.Lstat(filepath.Join(s.siteDir(e.Name()), currentLink)); err == nil {
			n++
		}
	}
	if n >= s.MaxSites {
		return fmt.Errorf("%w: can't create %q, this server allows %d sites (delete one that is no longer needed, or raise -max-sites)", ErrSiteLimit, name, s.MaxSites)
	}
	return nil
}

// Admit waits until fewer than maxParallelDeploys deploys are running, or
// ctx is done. Call it before reading or downloading what Deploy will
// extract, and release once Deploy returns. A deploy that would exceed
// MaxSites is refused with ErrSiteLimit, without waiting if that is already
// known.
func (s *Store) Admit(ctx context.Context, name string) (release func(), err error) {
	if err := s.checkSiteLimit(name); err != nil {
		return nil, err
	}
	s.slotsOnce.Do(func() { s.slots = make(chan struct{}, maxParallelDeploys) })
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// The last free site may have gone while this deploy waited.
	if err := s.checkSiteLimit(name); err != nil {
		<-s.slots
		return nil, err
	}
	return func() { <-s.slots }, nil
}

// Deploy extracts a gzipped tarball as a new deployment of site name and
// makes it live. It returns the deployment ID. meta may be nil. Callers
// that serve untrusted or concurrent deploys go through Admit first.
func (s *Store) Deploy(name string, r io.Reader, meta *Meta) (string, error) {
	if !ValidName(name) {
		return "", fmt.Errorf("invalid site name %q", name)
	}
	depDir := filepath.Join(s.siteDir(name), "deployments")
	if err := os.MkdirAll(depDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(depDir, ".incoming-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp) // no-op once renamed
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	assets := filepath.Join(s.siteDir(name), "assets")
	if err := os.MkdirAll(assets, 0o755); err != nil {
		return "", err
	}
	tmpAssets, err := os.MkdirTemp(assets, ".incoming-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpAssets) // no-op once renamed
	if err := os.Chmod(tmpAssets, 0o755); err != nil {
		return "", err
	}
	m, err := extract(tmp, filepath.Join(tmpAssets, "gzip"), r, s.maxBytes(), s.maxFiles())
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(tmp, "index.html")); err != nil {
		return "", errors.New("deployment has no index.html at its root (did you deploy the right directory?)")
	}
	// A bad _headers or _redirects rejects the deploy, so it never goes live.
	if m.Rules, err = rules.Load(os.DirFS(tmp)); err != nil {
		return "", fmt.Errorf("deployment rejected: %w", err)
	}
	if err := writeManifest(tmpAssets, m); err != nil {
		return "", err
	}

	if s.afterExtract != nil {
		s.afterExtract()
	}

	// From here to prune, hold the lock: a deployment renamed into place
	// before it goes live could otherwise be pruned by a concurrent deploy,
	// leaving current pointing at nothing. Extraction stays outside it.
	s.mu.Lock()
	defer s.mu.Unlock()
	// Admit's check was only an early answer: deploys of other new sites may
	// have gone live since. This one is exact, as sites appear under s.mu.
	if err := s.checkSiteLimit(name); err != nil {
		return "", err
	}
	id := newID()
	if meta != nil {
		b, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(depDir, id+".json"), b, 0o644); err != nil {
			return "", err
		}
	}
	// Assets go in place first, so a live deployment always has them.
	if err := os.Rename(tmpAssets, filepath.Join(assets, id)); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(depDir, id)); err != nil {
		_ = os.RemoveAll(filepath.Join(assets, id))
		return "", err
	}
	if err := s.setCurrent(name, id); err != nil {
		return "", err
	}
	s.prune(depDir, id)
	return id, nil
}

// setCurrent atomically points the site's current symlink at deployment id.
// Caller holds s.mu.
func (s *Store) setCurrent(name, id string) error {
	link := filepath.Join(s.siteDir(name), currentLink)
	tmpLink := link + ".tmp"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(filepath.Join("deployments", id), tmpLink); err != nil {
		return err
	}
	return os.Rename(tmpLink, link)
}

// Deployment is one retained deployment of a site.
type Deployment struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	Current   bool      `json:"current"`
	Meta      *Meta     `json:"meta,omitempty"`
}

// ErrDeploymentNotFound is returned by Rollback for an ID that is not a
// retained deployment of the site.
var ErrDeploymentNotFound = errors.New("deployment not found")

// ErrNoPrevious is returned by Rollback without an ID when no retained
// deployment is older than the current one.
var ErrNoPrevious = errors.New("no older deployment to roll back to")

// Deployments lists the site's retained deployments, newest first. It
// returns ErrNotFound if the site has none.
func (s *Store) Deployments(name string) ([]Deployment, error) {
	if !ValidName(name) {
		return nil, ErrNotFound
	}
	return s.deployments(name)
}

func (s *Store) deployments(name string) ([]Deployment, error) {
	depDir := filepath.Join(s.siteDir(name), "deployments")
	entries, err := os.ReadDir(depDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var current string
	if target, err := os.Readlink(filepath.Join(s.siteDir(name), currentLink)); err == nil {
		current = filepath.Base(target)
	}
	var out []Deployment
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		id := e.Name()
		out = append(out, Deployment{
			ID:        id,
			CreatedAt: deploymentTime(filepath.Join(depDir, id), id),
			Current:   id == current,
			Meta:      readMeta(filepath.Join(depDir, id+".json")),
		})
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	// IDs start with a UTC timestamp, so they sort by age.
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// deploymentTime is the creation time encoded in the ID, falling back to
// the directory's modification time.
func deploymentTime(dir, id string) time.Time {
	const layout = "20060102-150405.000"
	if len(id) >= len(layout) {
		if t, err := time.Parse(layout, id[:len(layout)]); err == nil {
			return t
		}
	}
	if fi, err := os.Stat(dir); err == nil {
		return fi.ModTime().UTC()
	}
	return time.Time{}
}

// Rollback makes the retained deployment id of site name live again and
// returns its ID. An empty id selects the newest deployment older than the
// current one. Rollback neither prunes nor creates a deployment.
func (s *Store) Rollback(name, id string) (string, error) {
	if !ValidName(name) {
		return "", ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	deps, err := s.deployments(name)
	if err != nil {
		return "", err
	}
	target := ""
	if id == "" {
		// deps is newest first: take the first one after current.
		seenCurrent := false
		for _, d := range deps {
			if seenCurrent {
				target = d.ID
				break
			}
			seenCurrent = d.Current
		}
		if target == "" {
			return "", ErrNoPrevious
		}
	} else {
		for _, d := range deps {
			if d.ID == id {
				target = d.ID
				break
			}
		}
		if target == "" {
			return "", fmt.Errorf("%w: %q", ErrDeploymentNotFound, id)
		}
	}
	if err := s.setCurrent(name, target); err != nil {
		return "", err
	}
	return target, nil
}

// Delete removes a site and all its deployments.
func (s *Store) Delete(name string) error {
	if !ValidName(name) {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(s.siteDir(name)); errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return os.RemoveAll(s.siteDir(name))
}

// Settings returns the settings of a site with a live deployment.
func (s *Store) Settings(name string) (Settings, error) {
	if _, err := s.Current(name); err != nil {
		return Settings{}, err
	}
	return s.readSettings(name), nil
}

// SetPublic records whether the site is served on Funnel. The site must
// have a live deployment.
func (s *Store) SetPublic(name string, public bool) error {
	if _, err := s.Current(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.readSettings(name)
	st.Public = public
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(s.siteDir(name), settingsFile)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// readSettings returns the stored settings, or the zero value (not public)
// if there are none or they can't be read.
func (s *Store) readSettings(name string) Settings {
	var st Settings
	if b, err := os.ReadFile(filepath.Join(s.siteDir(name), settingsFile)); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

// prune deletes all but the newest Keep deployments, always keeping
// current. Caller holds s.mu.
func (s *Store) prune(depDir, current string) {
	entries, err := os.ReadDir(depDir)
	if err != nil {
		return
	}
	var old []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != current {
			old = append(old, e.Name())
		}
	}
	sort.Strings(old) // IDs start with a UTC timestamp
	for len(old) > s.keep()-1 {
		_ = os.RemoveAll(filepath.Join(depDir, old[0]))
		_ = os.Remove(filepath.Join(depDir, old[0]+".json"))
		_ = os.RemoveAll(filepath.Join(filepath.Dir(depDir), "assets", old[0]))
		s.forgetManifest(filepath.Join(depDir, old[0]))
		old = old[1:]
	}
}

func readMeta(p string) *Meta {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m Meta
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

func newID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405.000") + "-" + hex.EncodeToString(b)
}

// Tar overhead allowed per permitted entry when bounding the inflated
// stream: its header, padding and any PAX or GNU long-name records.
const entryOverhead = 2 << 10

// extract unpacks a .tar.gz into dst. Only regular files and directories are
// written; symlinks, hardlinks and devices are ignored. Paths are confined
// to dst. Gzip copies of compressible files go under gzDst, and the
// returned manifest describes every file.
//
// The deployment may hold at most maxFiles entries (files plus directories)
// and max bytes of regular files. The inflated stream is bounded too, at max
// plus entryOverhead per permitted entry, so entries that are skipped rather
// than written can't inflate without limit.
func extract(dst, gzDst string, r io.Reader, max int64, maxFiles int) (*Manifest, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("not a gzip stream: %w", err)
	}
	defer gz.Close()
	// The extra 1 KiB is the end-of-archive marker.
	lr := &limitReader{r: gz, n: max + int64(maxFiles)*entryOverhead + 1<<10}
	tooBig := fmt.Errorf("deployment exceeds %d bytes", max)
	tr := tar.NewReader(lr)
	m := &Manifest{Version: manifestVersion, Files: map[string]FileEntry{}}
	var total int64
	entries := 0
	for {
		h, err := tr.Next()
		if lr.exceeded {
			return nil, tooBig
		}
		if err == io.EOF {
			return m, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading archive: %w", err)
		}
		rel := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if rel == "" {
			continue
		}
		// path.Clean only knows '/'. On Windows '\' is a separator too, so
		// "..\..\x" would survive it and filepath.Join would resolve it
		// outside dst. Reject such names on every OS so behaviour doesn't
		// depend on the host (IsLocal also refuses NUL, COM1, ... there).
		if strings.Contains(h.Name, `\`) || !filepath.IsLocal(filepath.FromSlash(rel)) {
			return nil, fmt.Errorf("archive entry %q: unsafe path", h.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if h.Typeflag == tar.TypeDir || h.Typeflag == tar.TypeReg {
			if entries++; entries > maxFiles {
				return nil, fmt.Errorf("deployment exceeds %d files", maxFiles)
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			total += h.Size
			if total > max {
				return nil, tooBig
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			e, err := writeFile(target, filepath.Join(gzDst, filepath.FromSlash(rel)), tr, h.Size)
			if lr.exceeded {
				return nil, tooBig
			}
			if err != nil {
				return nil, err
			}
			m.Files[rel] = e
		}
	}
}

// limitReader reads at most n bytes from r, then fails and sets exceeded.
// Unlike io.LimitReader it doesn't report the cut-off as a clean EOF, which
// tar could mistake for a truncated archive.
type limitReader struct {
	r        io.Reader
	n        int64
	exceeded bool
}

var errLimit = errors.New("inflated stream exceeds limit")

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		l.exceeded = true
		return 0, errLimit
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}
