// Package branchsync deploys sites straight from a GitHub branch: it polls
// each configured branch and, when the head commit changes, downloads the
// commit's tarball and deploys it through the store.
package branchsync

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/rosskukulinski/tspages/internal/store"
)

// Site maps a site to a branch of a GitHub repository.
type Site struct {
	Site   string `yaml:"site"`
	Repo   string `yaml:"repo"`   // owner/name
	Branch string `yaml:"branch"` // e.g. gh-pages
	Path   string `yaml:"path"`   // optional subdirectory holding the site; "" = repo root
}

// Source describes where the site is deployed from, for messages.
func (s Site) Source() string {
	src := "repo " + s.Repo + ", branch " + s.Branch
	if s.Path != "" {
		src += ", path " + s.Path
	}
	return src
}

type configFile struct {
	Sites []Site `yaml:"sites"`
}

var (
	repoPartRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	// A conservative subset of what git allows in branch names.
	branchRE = regexp.MustCompile(`^[A-Za-z0-9._/+-]{1,255}$`)
)

// LoadConfig reads and validates a sites.yaml file.
func LoadConfig(file string) ([]Site, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	sites, err := ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return sites, nil
}

// ParseConfig parses and validates sites.yaml content. Unknown keys are
// errors so typos don't silently disable a site.
func ParseConfig(b []byte) ([]Site, error) {
	var cf configFile
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cf); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range cf.Sites {
		s := &cf.Sites[i]
		if err := s.normalize(); err != nil {
			return nil, fmt.Errorf("sites[%d]: %w", i, err)
		}
		if seen[s.Site] {
			return nil, fmt.Errorf("sites[%d]: site %q listed twice", i, s.Site)
		}
		seen[s.Site] = true
	}
	return cf.Sites, nil
}

func (s *Site) normalize() error {
	if !store.ValidName(s.Site) {
		return fmt.Errorf("invalid site name %q (lowercase letters, digits and hyphens)", s.Site)
	}
	owner, name, ok := strings.Cut(s.Repo, "/")
	if !ok || !repoPartRE.MatchString(owner) || !repoPartRE.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("site %s: repo must be owner/name, got %q", s.Site, s.Repo)
	}
	if !validBranch(s.Branch) {
		return fmt.Errorf("site %s: invalid or missing branch %q", s.Site, s.Branch)
	}
	p := strings.Trim(s.Path, "/")
	if p != "" {
		if strings.Contains(s.Path, `\`) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
			return fmt.Errorf("site %s: path must be a plain relative directory, got %q", s.Site, s.Path)
		}
		if p == "." {
			p = ""
		}
	}
	s.Path = p
	return nil
}

func validBranch(b string) bool {
	if !branchRE.MatchString(b) {
		return false
	}
	if strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasPrefix(b, "-") ||
		strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") ||
		strings.Contains(b, "..") || strings.Contains(b, "//") {
		return false
	}
	for _, part := range strings.Split(b, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}
