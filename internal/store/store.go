// Package store manages site deployments on disk.
//
// Layout:
//
//	<root>/sites/<name>/deployments/<id>/...   immutable deployment trees
//	<root>/sites/<name>/current -> deployments/<id>   atomically swapped symlink
package store

import (
	"archive/tar"
	"compress/gzip"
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
)

const currentLink = "current"

// ErrNotFound is returned when a site has no live deployment.
var ErrNotFound = errors.New("site not found")

// Site names double as tailnet hostnames, so they follow DNS label rules.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidName reports whether name is usable as a site name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Store is a directory of sites. The zero value is not usable; set Root.
type Store struct {
	Root     string
	Keep     int   // deployments retained per site (including current); default 3
	MaxBytes int64 // max extracted size of one deployment; default 1 GiB

	mu sync.Mutex // serializes symlink swaps and pruning
}

// Site describes a site's live deployment.
type Site struct {
	Name       string    `json:"name"`
	Deployment string    `json:"deployment"`
	UpdatedAt  time.Time `json:"updated_at"`
	Meta       *Meta     `json:"meta,omitempty"`
}

// Meta records where a deployment came from. It is stored beside the
// deployment (deployments/<id>.json), never inside the served tree.
type Meta struct {
	DeployedBy string `json:"deployed_by,omitempty"`
	SourceURL  string `json:"source_url,omitempty"` // e.g. https://github.com/owner/repo
	Commit     string `json:"commit,omitempty"`
	Ref        string `json:"ref,omitempty"`
	RunURL     string `json:"run_url,omitempty"`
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
		})
	}
	return out, nil
}

// Deploy extracts a gzipped tarball as a new deployment of site name and
// makes it live. It returns the deployment ID. meta may be nil.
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
	if err := extract(tmp, r, s.maxBytes()); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(tmp, "index.html")); err != nil {
		return "", errors.New("deployment has no index.html at its root (did you deploy the right directory?)")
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
	if err := os.Rename(tmp, filepath.Join(depDir, id)); err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	link := filepath.Join(s.siteDir(name), currentLink)
	tmpLink := link + ".tmp"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(filepath.Join("deployments", id), tmpLink); err != nil {
		return "", err
	}
	if err := os.Rename(tmpLink, link); err != nil {
		return "", err
	}
	s.prune(depDir, id)
	return id, nil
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

// extract unpacks a .tar.gz into dst. Only regular files and directories are
// written; symlinks, hardlinks and devices are ignored. Paths are confined
// to dst.
func extract(dst string, r io.Reader, max int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("not a gzip stream: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading archive: %w", err)
		}
		rel := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if rel == "" {
			continue
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += h.Size
			if total > max {
				return fmt.Errorf("deployment exceeds %d bytes", max)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeFile(target, tr); err != nil {
				return err
			}
		}
	}
}

func writeFile(target string, r io.Reader) error {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
