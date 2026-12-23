package store

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/rosskukulinski/tailscale-pages/internal/rules"
)

// Deploy-time precompression and the per-deployment manifest.
//
// Each deployment's derived files live outside its site tree, so they can
// never collide with (or be fetched as) uploaded files:
//
//	<root>/sites/<name>/assets/<id>/manifest.json   sha256 and gzip flag per file, parsed _headers and _redirects
//	<root>/sites/<name>/assets/<id>/gzip/<path>     gzip copy of <path>
//
// Deployments made before this existed have no assets directory; they are
// served without ETags or gzip.

const (
	manifestVersion = 1
	gzipMinSize     = 1024 // files this size or smaller aren't worth compressing
)

// CompressibleTypes maps the extensions that are precompressed to the
// Content-Type served for them. Other files are stored and served as is.
var CompressibleTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".json": "application/json",
	".svg":  "image/svg+xml",
	".xml":  "text/xml; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".wasm": "application/wasm",
}

// Manifest describes the files of one deployment.
type Manifest struct {
	Version int                  `json:"version"`
	Files   map[string]FileEntry `json:"files"` // keyed by slash-separated path in the site tree
	// Rules are the deployment's parsed _headers and _redirects, validated
	// at deploy time. Nil when it has neither, or predates them.
	Rules *rules.Rules `json:"rules,omitempty"`

	dir string // assets directory of the deployment
}

// FileEntry describes one file of a deployment.
type FileEntry struct {
	SHA256 string `json:"sha256"`         // hex digest of the file as uploaded
	Size   int64  `json:"size"`           // bytes
	Gzip   bool   `json:"gzip,omitempty"` // a gzip copy exists
}

// File returns the entry for name, a slash-separated path in the site tree.
// It is safe to call on a nil Manifest.
func (m *Manifest) File(name string) (FileEntry, bool) {
	if m == nil {
		return FileEntry{}, false
	}
	e, ok := m.Files[name]
	return e, ok
}

// SiteRules returns the deployment's _headers and _redirects rules, or nil.
// It is safe to call on a nil Manifest.
func (m *Manifest) SiteRules() *rules.Rules {
	if m == nil {
		return nil
	}
	return m.Rules
}

// OpenGzip opens the gzip copy of name.
func (m *Manifest) OpenGzip(name string) (fs.File, error) {
	if m == nil {
		return nil, fs.ErrNotExist
	}
	return os.DirFS(filepath.Join(m.dir, "gzip")).Open(name)
}

// assetsDir returns the assets directory of the deployment tree at dir
// (<site>/deployments/<id> -> <site>/assets/<id>).
func assetsDir(dir string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(dir)), "assets", filepath.Base(dir))
}

// Manifest returns the manifest of the deployment tree at dir, as returned
// by Current, or nil if it has none (it predates manifests). Deployments are
// immutable, so manifests are cached.
func (s *Store) Manifest(dir string) *Manifest {
	s.mmu.Lock()
	m, ok := s.manifests[dir]
	s.mmu.Unlock()
	if ok {
		return m
	}
	m, err := readManifest(assetsDir(dir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil // don't cache what may be a transient failure
	}
	s.mmu.Lock()
	defer s.mmu.Unlock()
	if s.manifests == nil || len(s.manifests) >= 256 {
		s.manifests = map[string]*Manifest{}
	}
	s.manifests[dir] = m
	return m
}

func (s *Store) forgetManifest(dir string) {
	s.mmu.Lock()
	delete(s.manifests, dir)
	s.mmu.Unlock()
}

func readManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Version != manifestVersion {
		return nil, fs.ErrNotExist
	}
	if err := m.Rules.Compile(); err != nil {
		// Only a hand-edited manifest gets here: these were valid at deploy time.
		log.Printf("%s: ignoring its _headers and _redirects: %v", dir, err)
		m.Rules = nil
	}
	m.dir = dir
	return &m, nil
}

func writeManifest(dir string, m *Manifest) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644)
}

func compressible(rel string, size int64) bool {
	_, ok := CompressibleTypes[strings.ToLower(path.Ext(rel))]
	return ok && size > gzipMinSize
}

// writeFile writes r to target, hashing it on the way. For compressible
// files it also writes a gzip copy to gzTarget, kept only if it is smaller.
func writeFile(target, gzTarget string, r io.Reader, size int64) (FileEntry, error) {
	// A tar may hold the same path twice; don't leave an older gzip copy.
	if err := os.Remove(gzTarget); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return FileEntry{}, err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return FileEntry{}, err
	}
	defer f.Close()
	h := sha256.New()
	w := io.MultiWriter(f, h)

	var gzf *os.File
	var gw *gzip.Writer
	if compressible(target, size) {
		if err := os.MkdirAll(filepath.Dir(gzTarget), 0o755); err != nil {
			return FileEntry{}, err
		}
		if gzf, err = os.Create(gzTarget); err != nil {
			return FileEntry{}, err
		}
		defer gzf.Close()
		gw, _ = gzip.NewWriterLevel(gzf, gzip.BestCompression)
		w = io.MultiWriter(f, h, gw)
	}

	n, err := io.Copy(w, r)
	if err != nil {
		return FileEntry{}, err
	}
	if err := f.Close(); err != nil {
		return FileEntry{}, err
	}
	e := FileEntry{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}
	if gw != nil {
		if err := gw.Close(); err != nil {
			return FileEntry{}, err
		}
		if err := gzf.Close(); err != nil {
			return FileEntry{}, err
		}
		fi, err := os.Stat(gzTarget)
		if err != nil {
			return FileEntry{}, err
		}
		if e.Gzip = fi.Size() < n; !e.Gzip {
			if err := os.Remove(gzTarget); err != nil {
				return FileEntry{}, err
			}
		}
	}
	return e, nil
}
