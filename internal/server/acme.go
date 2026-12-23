package server

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
)

// acmeAccountKey is where a tsnet node keeps its Let's Encrypt account key,
// relative to the node's state dir.
const acmeAccountKey = "certs/acme-account.key.pem"

// shareACMEAccount copies the control node's ACME account key into a site
// node's state dir, so the site reuses the control node's Let's Encrypt
// account instead of registering its own. Let's Encrypt allows 10 new
// registrations per IP every 3 hours, which a handful of new sites (or PR
// previews) would otherwise use up (#49).
//
// It never overwrites a key the site already has, and does nothing if the
// control node has no key yet; the site then registers its own as before.
// It reports whether it copied the key.
func shareACMEAccount(controlDir, siteDir string) (bool, error) {
	dst := filepath.Join(siteDir, acmeAccountKey)
	if _, err := os.Lstat(dst); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	key, err := os.ReadFile(filepath.Join(controlDir, acmeAccountKey))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	certs := filepath.Dir(dst)
	if err := os.MkdirAll(certs, 0o700); err != nil {
		return false, err
	}
	// Write to a temp file and link it into place: the link fails if a key
	// appeared meanwhile, so an existing key is never replaced, and a
	// reader never sees a partial key.
	tmp, err := os.CreateTemp(certs, ".acme-account-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return false, err
	}
	if _, err := tmp.Write(key); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Link(tmp.Name(), dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("installing ACME account key: %w", err)
	}
	return true, nil
}

// shareControlACMEAccount gives site node hostname the control node's ACME
// account key before the node first comes up. A failure is logged and the
// site registers its own account.
func (s *Server) shareControlACMEAccount(hostname string) {
	copied, err := shareACMEAccount(filepath.Join(s.cfg.StateDir, s.cfg.ControlHost), filepath.Join(s.cfg.StateDir, hostname))
	if err != nil {
		log.Printf("[%s] sharing the control node's ACME account: %v", hostname, err)
	} else if copied {
		log.Printf("[%s] using the control node's ACME account", hostname)
	}
}
